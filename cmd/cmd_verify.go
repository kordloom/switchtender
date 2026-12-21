package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/decision"
	"github.com/kordloom/switchtender/internal/outcome"
	"github.com/kordloom/switchtender/internal/run"
	"github.com/kordloom/switchtender/internal/util"
	"github.com/kordloom/switchtender/witness"
)

// verifyPubkey is the key fingerprint a relying party pins, so a receipt signed by any other key is
// refused. Empty trusts whatever key the receipt names, which checks integrity but not provenance.
var verifyPubkey string

// verifyWitnessPubkey is the witness key a relying party pins, as the sha256 key id or the raw hex
// public key. Only countersignatures and a statement by that key count. Empty counts every witness
// whose countersignature verifies, which checks the signatures but not whose they are.
var verifyWitnessPubkey string

// verifyWitness is the path of the witness's signed statement for the producer key, as served at
// GET /v1/installs/{key}/attestation. Empty holds the document to no statement.
var verifyWitness string

// verifyTSACerts are the SHA-256 certificate fingerprints of the timestamp authorities a relying
// party pins. A timestamp token counts as an anchor only when its signer certificate, or one it
// carries that directly signed the signer's, matches one, and with any given a token that matches
// none fails. Empty names each token's signer and counts none.
var verifyTSACerts []string

// verifyCmd checks a run receipt offline.
var verifyCmd = &cobra.Command{
	Use:   "verify <receipt-file>",
	Short: "Verify a run receipt offline, with no database and no network.",
	Long: `Verify a run receipt written by switchtender receipt.

This trusts nothing this server says. It recomputes every chain link from the receipt's own claims,
checks the producer's signature covers the exact bytes, and confirms any anchors name an entry the
receipt holds. It reads only the file, reaches no database and no network, and does not run this
server, so a relying party can check a receipt on a machine that has never seen this install.

Pass --pubkey with the fingerprint the producer published to tie the result to a key you obtained out
of band. Without it the receipt is checked against the key it names, which proves it was not altered
but not who signed it, and the verdict reads INTACT, BUT UNIDENTIFIED instead of VERIFIED. An empty
--pubkey is refused, since that is what a failed key fetch leaves behind.

A timestamp token an anchor carries is checked against the certificate the token itself carries,
and anyone can make such a certificate. So each token's signer is printed by its certificate's
subject and SHA-256 fingerprint, with the certificate the token carries that issued it, for you
to hold against an authority you trust. Pass --tsa-cert with an authority's certificate
fingerprint, as sha256:<hex>, bare hex, or the colon pairs openssl prints, once per authority you
accept. A token counts as an anchor when its signer certificate or that issuer matches one, and a
token that matches none fails the receipt. Without --tsa-cert each token reads UNPINNED, is not
counted on the anchors line, and does not change the verdict. An empty --tsa-cert is refused.

A countersignature an outside witness made over an entry is verified and counted on the witness
line. Pass --witness-pubkey with the key the witness publishes, either the sha256 key id or the raw
hex public key, to count only that witness: a countersignature by any other key is named and not
counted. Pass --witness with the statement the witness serves for the producer key, from GET
/v1/installs/<key id>/attestation, to hold the document to it: the statement must verify, be
signed by the pinned witness when one is pinned, name the producer key and install that signed the
document, record no refused push, and the document must reproduce the newest entry the witness
countersigned. A document that ends before that entry is not checkable against the statement and
never reads VERIFIED, and neither does a statement of a witness that holds nothing for the install
yet.`,
	Args: cobra.ExactArgs(1),
	RunE: runVerify,
}

// init registers the verify command.
func init() {
	verifyCmd.Flags().StringVar(&verifyPubkey, "pubkey", "",
		"Key fingerprint (sha256:...) to pin, refusing a receipt signed by any other key.")
	verifyCmd.Flags().StringVar(&verifyWitnessPubkey, "witness-pubkey", "",
		"Witness key to pin, as the sha256 key id or the raw hex public key. Only its "+
			"countersignatures and its statement count.")
	verifyCmd.Flags().StringVar(&verifyWitness, "witness", "",
		"Witness statement file, from GET /v1/installs/<key id>/attestation, to hold the receipt to.")
	verifyCmd.Flags().StringArrayVar(&verifyTSACerts, "tsa-cert", nil,
		"Timestamp authority certificate SHA-256 fingerprint to pin, repeatable. Only a token "+
			"signed by that certificate, or one it carries that directly signed the signer's, counts.")
	rootCmd.AddCommand(verifyCmd)
}

// runVerify checks one receipt file and reports the verdict.
func runVerify(cmd *cobra.Command, args []string) error {
	if err := refuseEmptyPin(cmd, "pubkey", verifyPubkey); err != nil {
		return err
	}
	if err := refuseEmptyPin(cmd, "witness-pubkey", verifyWitnessPubkey); err != nil {
		return err
	}
	for _, pin := range verifyTSACerts {
		if err := refuseEmptyPin(cmd, "tsa-cert", pin); err != nil {
			return err
		}
		if _, err := audit.AuthorityPinFingerprint(pin); err != nil {
			return err
		}
	}
	var witnessPin string
	if strings.TrimSpace(verifyWitnessPubkey) != "" {
		pin, err := audit.WitnessPinKeyID(verifyWitnessPubkey)
		if err != nil {
			return err
		}
		witnessPin = pin
	}
	statement, err := readWitnessStatement(cmd)
	if err != nil {
		return err
	}
	signed, err := os.ReadFile(args[0])
	if err != nil {
		return fmt.Errorf("read receipt: %w", err)
	}
	rep, err := audit.VerifyBundle(signed, verifyPubkey, audit.WithAuthorityPins(verifyTSACerts...))
	if err != nil {
		return err
	}
	var held *audit.StatementCheck
	if statement != nil {
		held = audit.CheckWitnessStatement(rep, signed, statement, witnessPin)
	}

	out := cmd.OutOrStdout()
	noun := documentNoun(rep.Subject)
	mark := func(ok bool) string {
		if ok {
			return "OK"
		}
		return "FAILED"
	}
	fmt.Fprintf(out, "subject      %s %s\n", rep.Subject.Type, rep.Subject.ID)
	fmt.Fprintf(out, "signed by    %s\n", rep.KeyID)
	if rep.SignatureProblem != "" {
		fmt.Fprintf(out, "signature    %s (%s)\n", mark(rep.SignatureOK), printable(rep.SignatureProblem))
	} else {
		fmt.Fprintf(out, "signature    %s\n", mark(rep.SignatureOK))
	}
	// Whether a key was pinned decides what the verdict can claim, so it gets its own line rather
	// than being left for a reader to infer from a flag they may not have typed. The wording is the
	// browser verifier's, so the two never drift in a reader's memory.
	pinned := strings.TrimSpace(verifyPubkey) != ""
	if pinned {
		fmt.Fprintln(out, "pin          OK (matches the fingerprint you pinned, so this is that install's key)")
	} else {
		fmt.Fprintf(out, "pin          NONE (this says the %s was signed, not who signed it)\n", noun)
	}
	if rep.ChainOK {
		fmt.Fprintf(out, "chain        OK (%d entries recompute, head seq %d)\n", rep.ClaimCount, rep.Head.Seq)
	} else {
		fmt.Fprintf(out, "chain        FAILED (%s)\n", chainProblem(rep))
	}
	printAnchors(out, rep)
	printWitness(out, rep, held, witnessPin, noun)
	// A caption states what the result means, so it has to follow the result. The parenthetical
	// used to assert the passing case beside a FAILED, which read as a verifier contradicting
	// itself on the one line a reader looks at hardest.
	if rep.OutcomePresent {
		fmt.Fprintf(out, "outcome      %s (%s what the chain committed)\n",
			mark(rep.OutcomeDigestOK), matchWord(rep.OutcomeDigestOK))
		if rep.OutcomeDigestOK {
			printOutcome(out, rep.OutcomeBody)
		}
	}
	if rep.DecisionsPresent > 0 {
		fmt.Fprintf(out, "decisions    %s (%d, each %s what the chain committed)\n",
			mark(rep.DecisionsOK), rep.DecisionsPresent, matchWord(rep.DecisionsOK))
		for _, d := range rep.Decisions {
			fmt.Fprintf(out, "  %s %s, binding spec %s\n", d.Verdict, decidedBy(d), d.SpecDigest)
			if line := reasonLine(d.ReasonState, d.Reason, d.RedactedCategory); line != "" {
				fmt.Fprintf(out, "    reason   %s\n", line)
			}
			if d.SeparationOfDuties != nil {
				fmt.Fprintf(out, "    separation of duties %s\n", sodLine(d.SeparationOfDuties))
			}
		}
	}
	if rep.CorrectionsPresent > 0 {
		fmt.Fprintf(out, "corrections  %s (%d, each %s what the chain committed)\n",
			mark(!rep.CorrectionsFailed), rep.CorrectionsPresent, matchWord(!rep.CorrectionsFailed))
		for _, c := range rep.Corrections {
			fmt.Fprintf(out, "  by %s to decision %s: %s\n", c.Actor, c.DecisionID,
				reasonLine(c.ReasonState, c.Reason, c.RedactedCategory))
		}
	}
	if rep.SpecPresent || rep.DecisionsPresent > 0 {
		fmt.Fprintf(out, "spec         %s (%s)\n", mark(rep.SpecConsistent), specVerdict(rep))
		// A tree receipt discloses nothing beside its leaves and prints no disclosed line, so what
		// the mask took out of its spec is said here instead.
		if len(rep.Disclosed) == 0 && rep.SpecMasked > 0 {
			fmt.Fprintf(out, "  masked     %s\n", maskedSpec(rep))
		}
	}
	// A release says which step a decision released and with what spec, so each verified one is
	// named with the decisions it derives from. Whether it was held to the steps the outcome says
	// ran is stated rather than implied, since a receipt can carry releases and withhold its outcome.
	if rep.ReleaseEntries > 0 {
		fmt.Fprintf(out, "releases     %s (%s)\n", mark(rep.ReleasesOK && rep.ReleasesConsistent),
			releaseSummary(rep))
		for _, r := range rep.Releases {
			fmt.Fprintf(out, "  step %s attempt %d spec %s released by %s\n", printable(r.Step),
				r.Attempt, r.SpecDigest, releasedBy(r.Roots))
		}
	}
	// Every member the chain link does not commit, in one of three states. What was checked is
	// counted by member and a redacted one is named. The unchecked ones follow the verdict, which
	// counts them, so a verdict never stands for more than was checked.
	if len(rep.Disclosed) > 0 {
		checked, unchecked, redacted := disclosedCounts(rep.Disclosed)
		// A secret masked out of the disclosed spec is a redaction too. The spec still checks,
		// since its digest was taken over the masked text, and a count of no redaction beside it
		// would tell a reader they held the whole command when the mask had taken part of it.
		redacted += rep.SpecMasked
		fmt.Fprintf(out, "disclosed    %d checked, %d unchecked, %d redacted\n", checked, unchecked,
			redacted)
		if line := checkedMembers(rep.Disclosed); line != "" {
			fmt.Fprintf(out, "  checked    %s\n", line)
		}
		for _, m := range rep.Disclosed {
			if m.State == audit.MemberRedacted && m.With == "" {
				fmt.Fprintf(out, "  redacted   claim %d %s: %s\n", m.Claim, printable(m.Member),
					printable(m.Detail))
			}
		}
		if rep.SpecMasked > 0 {
			fmt.Fprintf(out, "  redacted   %s\n", maskedSpec(rep))
		}
	}
	// A record under the unkeyed form verifies, and a reader should still know its digest confirms
	// a guess for anyone holding the document.
	for _, l := range rep.LegacyRecords {
		fmt.Fprintf(out, "legacy       %s is committed under the unkeyed digest form from before "+
			"nonces, which anyone who can guess it can confirm\n", l)
	}

	if !rep.OK() || (held != nil && held.State == audit.StatementFailed) {
		failed := failedChecks(rep)
		switch {
		case rep.OK():
			failed = "the witness statement does not hold: " + printable(held.Problem)
		case held != nil && held.State == audit.StatementFailed:
			failed += "; the witness statement does not hold: " + printable(held.Problem)
		}
		fmt.Fprintln(out, "\nNOT VERIFIED: "+failed)
		return fmt.Errorf("%s did not verify: %s", noun, failed)
	}
	// A statement the document cannot be held to says nothing about it either way, so it never
	// stands behind a VERIFIED, and the relying party who asked for the witness is told why.
	if held != nil && !held.OK() {
		fmt.Fprintf(out, "\nNOT VERIFIED: this %s is not checkable against the witness statement: "+
			"%s\n", noun, printable(held.Problem))
		return fmt.Errorf("%s is not checkable against the witness statement: %s", noun,
			printable(held.Problem))
	}
	// Without a pin a forged receipt earned the same VERIFIED as a genuine one, because any key signs
	// its own bundle. The unpinned result is its own verdict, the one the browser verifier gives.
	if !pinned {
		fmt.Fprintf(out, "\nINTACT, BUT UNIDENTIFIED%s: nothing %shas been altered since this %s "+
			"was signed. Who signed it is unchecked, because no key was pinned. Pass --pubkey with "+
			"the fingerprint the producing install publishes at /.well-known/loomseal.json.\n",
			uncheckedQualifier(rep), checkedScope(rep), noun)
		printUnchecked(out, rep)
		return nil
	}
	fmt.Fprintf(out, "\nVERIFIED%s: nothing %shas been altered since this %s was signed\n",
		uncheckedQualifier(rep), checkedScope(rep), noun)
	printUnchecked(out, rep)
	return nil
}

// readWitnessStatement reads the witness statement --witness names, nil when the flag is not given.
// A statement that does not parse is an error rather than a statement that fails, since nothing in
// it was read.
func readWitnessStatement(cmd *cobra.Command) (*witness.Statement, error) {
	if !cmd.Flags().Changed("witness") && verifyWitness == "" {
		return nil, nil
	}
	if strings.TrimSpace(verifyWitness) == "" {
		return nil, fmt.Errorf("--witness was given an empty value. Pass the statement file the " +
			"witness serves, or leave --witness off to hold the document to no statement")
	}
	raw, err := os.ReadFile(verifyWitness)
	if err != nil {
		return nil, fmt.Errorf("read witness statement: %w", err)
	}
	var st witness.Statement
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("parse witness statement: %w", err)
	}
	return &st, nil
}

// printAnchors writes the anchors line, then the certificate that signed each timestamp token the
// document carries.
//
// A token is checked against the certificate it carries, so one signed by a certificate made on the
// spot verifies as well as one from a real authority. Counting it as an anchor that fixes the chain
// with no signer named would leave a reader nothing to hold it against. So each signer is named by
// subject and fingerprint, with the carried certificate that issued it, and a token counts only
// when one of the two matches a pinned authority. With no pin a token reads UNPINNED, is not
// counted, and the verdict does not change. The status word is UNPINNED only when the anchors
// otherwise hold, so it never hides a FAILED. An anchor with no token is checked only by fetching
// where it was published, which this command does not do, so it is named and not counted either.
func printAnchors(out io.Writer, rep *audit.BundleReport) {
	if rep.AnchorCount == 0 {
		fmt.Fprintln(out, "anchors      none (nothing outside this install fixes its position)")
		return
	}
	unpinned := 0
	for _, s := range rep.TimestampSigners {
		if s.PinnedBy == "" {
			unpinned++
		}
	}
	status := "OK"
	if !rep.AnchorsOK {
		status = "FAILED"
	}
	detail := fmt.Sprintf("%d of %d counted", rep.AnchorsCounted, rep.AnchorCount)
	switch {
	case unpinned > 0 && rep.AuthorityPins == 0:
		if rep.AnchorsOK {
			status = "UNPINNED"
		}
		detail += fmt.Sprintf(": no timestamp authority was pinned, so nothing ties the %s below "+
			"to one you trust", util.Plural(unpinned, "signer", "signers"))
	case unpinned > 0:
		detail += fmt.Sprintf(": %d %s by no timestamp authority you pinned", unpinned,
			util.Plural(unpinned, "token is signed", "tokens are signed"))
	}
	fmt.Fprintf(out, "anchors      %s (%s)\n", status, detail)
	if n := rep.AnchorsNotFetched; n > 0 {
		fmt.Fprintf(out, "  %d with no timestamp token, not fetched here and not counted: %s\n", n,
			util.Plural(n, "its position rests on where it was published",
				"their positions rest on where they were published"))
	}
	for _, s := range rep.TimestampSigners {
		fmt.Fprintf(out, "  token at seq %d, %s\n", s.Seq, s.State(rep.AuthorityPins))
		fmt.Fprintf(out, "    signer       %s\n", valueOr(printable(s.Subject), "no subject named"))
		fmt.Fprintf(out, "    fingerprint  %s\n", s.Fingerprint)
		if s.IssuerFingerprint != "" {
			fmt.Fprintf(out, "    issued by    %s\n",
				valueOr(printable(s.IssuerSubject), "no subject named"))
			fmt.Fprintf(out, "    fingerprint  %s\n", s.IssuerFingerprint)
		}
	}
	for _, p := range rep.TimestampProblems {
		fmt.Fprintf(out, "  %s\n", printable(p))
	}
	for _, p := range rep.PinProblems {
		fmt.Fprintf(out, "  %s\n", printable(p))
	}
}

// maskedSpec says how many secret values the mask took out of the disclosed spec, and what that
// leaves the spec digest covering.
func maskedSpec(rep *audit.BundleReport) string {
	where := "the disclosed spec"
	for _, m := range rep.Disclosed {
		if m.Member == "spec_body" {
			where = fmt.Sprintf("claim %d spec_body", m.Claim)
			break
		}
	}
	return fmt.Sprintf("%s: %d %s masked, so the spec digest covers the masked text, not what "+
		"the mask hid", where, rep.SpecMasked,
		util.Plural(rep.SpecMasked, "secret value", "secret values"))
}

// printWitness writes the witness line: OK with what the counted witness countersigned, FAILED with
// why, NOT CHECKABLE when a statement was given that the document cannot be held to, or none. The
// counted witness is the pinned one, else the statement's signer, else every witness whose
// countersignature verifies. A countersignature by any other key is named beneath and not counted.
func printWitness(out io.Writer, rep *audit.BundleReport, held *audit.StatementCheck, pin, noun string) {
	key := pin
	if key == "" && held != nil {
		key = held.SignerKeyID
	}
	count, newest := rep.WitnessAttested, rep.WitnessNewestSeq
	by := strings.Join(rep.WitnessKeyIDs, " and ")
	if key != "" {
		count, newest = rep.WitnessedBy(key)
		by = key
	}
	ok := false
	switch {
	case held != nil && held.State == audit.StatementFailed:
		fmt.Fprintf(out, "witness      FAILED (%s)\n", printable(held.Problem))
	case len(rep.WitnessProblems) > 0:
		fmt.Fprintf(out, "witness      FAILED (%d %s countersigned by a witness %s)\n",
			len(rep.WitnessProblems), util.Plural(len(rep.WitnessProblems), "entry", "entries"),
			util.Plural(len(rep.WitnessProblems), "does not verify", "do not verify"))
	case held != nil && !held.OK():
		fmt.Fprintf(out, "witness      NOT CHECKABLE (%s)\n", printable(held.Problem))
	case held != nil:
		ok = true
		fmt.Fprintf(out, "witness      OK (%d %s countersigned by %s, newest seq %d, for "+
			"producer %s%s)\n", count, util.Plural(count, "beat", "beats"), by,
			max(newest, held.LastSeq), rep.KeyID, notesSuffix(held.NotesTotal))
		fmt.Fprintf(out, "  this %s reproduces seq %d, the newest entry the witness countersigned. "+
			"%s The witness refused no push.\n", noun, held.LastSeq, rootSentence(held, noun))
	case count > 0:
		ok = true
		fmt.Fprintf(out, "witness      OK (%d %s countersigned by %s, newest seq %d, for producer %s)\n",
			count, util.Plural(count, "beat", "beats"), by, newest, rep.KeyID)
	case key != "":
		fmt.Fprintf(out, "witness      none (the pinned witness %s countersigned nothing in this %s)\n",
			key, noun)
	default:
		fmt.Fprintln(out, "witness      none (no outside witness countersigned this chain)")
	}
	for _, p := range rep.WitnessProblems {
		fmt.Fprintf(out, "  %s\n", printable(p))
	}
	for _, other := range rep.WitnessKeyIDs {
		if key == "" || other == key {
			continue
		}
		n, _ := rep.WitnessedBy(other)
		fmt.Fprintf(out, "  %d %s countersigned by %s, which is not the witness this %s is held "+
			"to, so not counted\n", n, util.Plural(n, "beat", "beats"), other, noun)
	}
	if ok && pin == "" {
		fmt.Fprintln(out, "  no witness key was pinned, so this says a witness signed, not which "+
			"one. Pass --witness-pubkey with the key the witness publishes.")
	}
}

// notesSuffix is what the witness line ends with when the witness noted something about its
// coverage of the install: the count, which never fails the document.
func notesSuffix(notes int64) string {
	switch {
	case notes == 1:
		return ", 1 note"
	case notes > 1:
		return fmt.Sprintf(", %d notes", notes)
	}
	return ""
}

// rootSentence says whether a held statement's tree root was compared, and when it was not, what
// the link alone shows.
func rootSentence(held *audit.StatementCheck, noun string) string {
	if held.RootCompared {
		return fmt.Sprintf("The tree over its first %d entries matches the root the witness holds.",
			held.Size)
	}
	return fmt.Sprintf("The link there commits to every entry before it, and the tree root was not "+
		"compared, since this %s does not carry every entry from seq 1.", noun)
}

// uncheckedQualifier is what follows the verdict word when the document discloses members nothing
// checked: their count, so the word never stands alone over something it did not cover.
func uncheckedQualifier(rep *audit.BundleReport) string {
	if rep.DisclosedUnchecked == 0 {
		return ""
	}
	return fmt.Sprintf(", %d disclosed %s unchecked", rep.DisclosedUnchecked,
		util.Plural(rep.DisclosedUnchecked, "record", "records"))
}

// checkedScope narrows what the verdict says was not altered to what was checked, when anything was
// left unchecked.
func checkedScope(rep *audit.BundleReport) string {
	if rep.DisclosedUnchecked == 0 {
		return ""
	}
	return "it checked "
}

// printUnchecked names each unchecked disclosed record after the verdict that counts them.
func printUnchecked(out io.Writer, rep *audit.BundleReport) {
	for _, m := range rep.Disclosed {
		if m.State == audit.MemberUnchecked && m.With == "" {
			fmt.Fprintf(out, "  unchecked  claim %d %s: %s\n", m.Claim, printable(m.Member),
				printable(m.Detail))
		}
	}
}

// printable returns s as it can be written to a terminal: unchanged when every character prints,
// and quoted otherwise. A member name or a claim type is written by whoever produced the document,
// and one carrying control characters must not act on the terminal reading it. Escape, carriage
// return, the C1 range, and bytes that are not UTF-8 are all quoted.
func printable(s string) string {
	for rest := s; rest != ""; {
		c, size := utf8.DecodeRuneInString(rest)
		if !unicode.IsPrint(c) || (c == utf8.RuneError && size == 1) {
			return strconv.Quote(s)
		}
		rest = rest[size:]
	}
	return s
}

// disclosedCounts counts disclosed records by state, a member and the one it travels with counted
// once.
func disclosedCounts(members []audit.DisclosedMember) (checked, unchecked, redacted int) {
	for _, m := range members {
		if m.With != "" {
			continue
		}
		switch m.State {
		case audit.MemberChecked:
			checked++
		case audit.MemberUnchecked:
			unchecked++
		case audit.MemberRedacted:
			redacted++
		}
	}
	return checked, unchecked, redacted
}

// checkedMembers names the checked records by member, with how many of each, in name order.
func checkedMembers(members []audit.DisclosedMember) string {
	counts := map[string]int{}
	for _, m := range members {
		if m.State == audit.MemberChecked && m.With == "" {
			counts[m.Member]++
		}
	}
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s %d", printable(name), counts[name]))
	}
	return strings.Join(parts, ", ")
}

// documentNoun names the file being verified by what its claims are about. A receipt is about one
// run. The same command reads the whole-install bundle, whose subject is the fleet, and calling that
// a receipt told its reader they were holding the record of one change when they held the record of
// every change the install made.
func documentNoun(subject audit.BundleSubject) string {
	if subject.Type == "run" {
		return "receipt"
	}
	return "bundle"
}

// chainProblem says why the chain did not verify, in the verifier's own words, which name the fault
// and where it is. The position alone was printed as a link that does not recompute, and the entry
// after a gap recomputes, so a bundle missing seq 10 sent its reader to seq 11. A report that carries
// no reason, which the verifier never produces, falls back to the position.
func chainProblem(rep *audit.BundleReport) string {
	if rep.ChainProblem != "" {
		return rep.ChainProblem
	}
	return fmt.Sprintf("the chain does not verify at seq %d", rep.BrokeAtSeq)
}

// refuseEmptyPin refuses a pin flag that was given with nothing in it. A pin is usually filled in by
// a command that fetches the published key, and when that fetch fails the flag arrives empty: the
// verifier then checked against whatever key the file named and reported success, so a pin that was
// asked for silently became none at all.
func refuseEmptyPin(cmd *cobra.Command, flag, value string) error {
	if cmd.Flags().Changed(flag) && strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: --%s was given an empty value, most often because the command that "+
			"fetched the key failed. Pass the published fingerprint, or leave --%s off to check "+
			"integrity alone", errEmptyPin, flag, flag)
	}
	return nil
}

// shortDigest renders a digest at a length a person can compare across two receipts by eye, which is
// what a reader actually does with it: the full value is in the record either way.
func shortDigest(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

// matchWord is the caption verb for a digest comparison, in the tense the result calls for.
func matchWord(ok bool) string {
	if ok {
		return "matches"
	}
	return "does not match"
}

// failedChecks names the checks that did not pass, so a refusal says what is wrong rather than only
// that something is. A reader holding a refused receipt needs to know whether the signature failed,
// the chain broke, or the approved change is not the change that ran; those are different problems
// with different owners.
func failedChecks(rep *audit.BundleReport) string {
	noun := documentNoun(rep.Subject)
	var failed []string
	switch {
	case !rep.SignatureOK && rep.SignatureProblem != "":
		failed = append(failed, printable(rep.SignatureProblem))
	case !rep.SignatureOK:
		failed = append(failed, "the signature does not cover these bytes")
	}
	if !rep.ChainOK {
		failed = append(failed, chainProblem(rep))
	}
	// Only when the receipt carries an anchor. Anchors are not trusted over a chain that does not
	// recompute, so a broken chain marks them failed too, and a receipt holding no anchor at all was
	// reported as having one that does not prove its position. That sends a reader looking for a
	// problem with evidence the receipt never claimed to have.
	if !rep.AnchorsOK && rep.AnchorCount > 0 {
		if len(rep.TimestampProblems) > 0 {
			failed = append(failed, "a timestamp token does not fix the link its anchor names")
		}
		if len(rep.PinProblems) > 0 {
			failed = append(failed, "a timestamp token is signed by no timestamp authority you pinned")
		}
		if len(rep.TimestampProblems) == 0 && len(rep.PinProblems) == 0 {
			failed = append(failed, "an anchor names a position this "+noun+" does not prove")
		}
	}
	if rep.OutcomePresent && !rep.OutcomeDigestOK {
		failed = append(failed, "the disclosed outcome is not what the chain committed")
	}
	if !rep.DecisionsOK {
		failed = append(failed, "a disclosed decision is not what the chain committed")
	}
	if rep.CorrectionsFailed {
		failed = append(failed, "a disclosed correction is not what the chain committed")
	}
	if rep.SpansUnbound {
		failed = append(failed, "a span beat's members disagree with the path its link committed")
	}
	if len(rep.CaseVariants) > 0 {
		failed = append(failed, "a member's name differs only in case from one a check reads ("+
			printable(strings.Join(rep.CaseVariants, ", "))+"), so a reader folding case would "+
			"take one for the other")
	}
	if len(rep.WitnessProblems) > 0 {
		failed = append(failed, "a witness countersignature does not verify over the entry it "+
			"rides on ("+printable(strings.Join(rep.WitnessProblems, "; "))+")")
	}
	if len(rep.LegacyAfterKeyed) > 0 {
		failed = append(failed, "a disclosed record sits on an unkeyed digest after the keyed form "+
			"began ("+strings.Join(rep.LegacyAfterKeyed, ", ")+"), so it is not an entry from "+
			"before nonces")
	}
	if !rep.SpecConsistent {
		if approvedAndExecuted(rep) {
			failed = append(failed, "the approved and the executed change are not the same")
		} else {
			failed = append(failed, "the spec digests this "+noun+" discloses do not agree")
		}
	}
	// Only a disclosed release can fail either check, so a report naming none says nothing here.
	if rep.ReleasesPresent > 0 && (!rep.ReleasesOK || !rep.ReleasesConsistent) {
		failed = append(failed, "a disclosed release does not hold ("+
			printable(strings.Join(rep.ReleaseProblems, "; "))+")")
	}
	if len(failed) == 0 {
		return "a check did not pass"
	}
	return strings.Join(failed, "; ")
}

// releaseSummary says how many step releases the document carries and discloses, and what each
// disclosed one was held to: the entry's digest, and the step the outcome names when a verified
// outcome naming its steps is disclosed.
func releaseSummary(rep *audit.BundleReport) string {
	count := fmt.Sprintf("%d", rep.ReleasesPresent)
	if rep.ReleaseEntries != rep.ReleasesPresent {
		count = fmt.Sprintf("%d %s, %d disclosed", rep.ReleaseEntries,
			util.Plural(rep.ReleaseEntries, "release entry", "release entries"), rep.ReleasesPresent)
	}
	switch {
	case rep.ReleasesPresent == 0:
		return count
	case !rep.ReleasesOK || !rep.ReleasesConsistent:
		return count + ", not every one holds, as the verdict below says"
	case rep.ReleasesCompared:
		return count + ", each matches what the chain committed and the step the outcome names"
	case !rep.OutcomePresent:
		return count + ", each matches what the chain committed, not held to an outcome since " +
			"none is disclosed"
	case rep.OutcomeDigestOK:
		return count + ", each matches what the chain committed, not held to the outcome, which " +
			"is disclosed as its summary and names no steps"
	default:
		return count + ", each matches what the chain committed, not held to an outcome that " +
			"does not match its digest"
	}
}

// releasedBy names the decisions a release derives from, each by its verdict and who made it, as
// the receipt shows them. A decision the receipt does not show as verified is named by its id.
func releasedBy(roots []audit.DisclosedReleaseRoot) string {
	if len(roots) == 0 {
		return "no decision"
	}
	parts := make([]string, 0, len(roots))
	for _, root := range roots {
		if root.Verdict == "" {
			parts = append(parts, "decision "+printable(root.ID)+", not shown as verified")
			continue
		}
		by := valueOr(printable(root.Actor), "no actor recorded")
		parts = append(parts, root.Verdict+" ("+by+")")
	}
	return strings.Join(parts, " and ")
}

// reasonLine says what a receipt shows of a reason: the verified text, quoted so nothing in it can
// act on the terminal printing it, that it was redacted and why, or that the chain commits one the
// document does not disclose. It is empty for a decision given no reason.
func reasonLine(state, text, category string) string {
	switch state {
	case audit.ReasonVerified:
		return fmt.Sprintf("%q (opens the commitment the chain holds)", text)
	case audit.ReasonRedacted:
		return "redacted (" + category + "), its commitment stays on the chain and cannot be opened"
	case audit.ReasonWithheld:
		return "committed by the chain and not disclosed in this document"
	}
	return ""
}

// sodLine says how separation of duties applied to a decision on an agent's run: whether a rule
// required an independent approver, whose account counted as the requester, who decided, and the
// result.
func sodLine(s *decision.SeparationOfDuties) string {
	result := "not required"
	switch s.Result {
	case decision.SoDSatisfied:
		result = "required and satisfied"
	case decision.SoDNotApplicable:
		result = "not applicable, a denial is never restricted"
	}
	independent := "the same account"
	if s.Independent {
		independent = "an independent account"
	}
	return fmt.Sprintf("%s: requester %s (the agent's bound account), decided by %s, %s", result,
		s.Requester, s.Decider, independent)
}

// valueOr returns v, or fallback when v is empty.
func valueOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// decidedBy says who made a decision, as far as the chain recorded it. A decision an install
// serving open recorded before such decisions named their caller carries no actor, and printing the
// empty fields made the line read "by  ()".
//
// The account follows the name when the decider acted for one, since a token's label alone reads
// the same for two tokens on different accounts. The account is left off when it only repeats the
// name, as it does for a person's browser session, and the type is left off when it only repeats
// the name, as the caller class an install serving open records does.
func decidedBy(d audit.DisclosedDecision) string {
	if d.Actor == "" {
		return "with no actor recorded"
	}
	by := "by " + d.Actor
	if d.ActorType != "" && d.ActorType != d.Actor {
		by += " (" + d.ActorType + ")"
	}
	if d.OnBehalfOf != "" && d.OnBehalfOf != d.Actor {
		by += " on behalf of " + d.OnBehalfOf
	}
	return by
}

// specVerdict says which spec digests the receipt let the spec check compare and whether they
// agreed, naming only the ones present. The line used to name the approved, executed, and disclosed
// digests on every receipt, which told a reader that a change which was rejected had been approved
// and executed.
func specVerdict(rep *audit.BundleReport) string {
	var names []string
	for _, verdict := range []string{"approved", "rejected"} {
		if hasVerdict(rep, verdict) {
			names = append(names, verdict)
		}
	}
	if name := outcomeName(rep); name != "" && !slices.Contains(names, name) {
		names = append(names, name)
	}
	if rep.SpecPresent {
		names = append(names, "disclosed")
	}
	var subject string
	switch len(names) {
	case 0:
		return "no spec digest to compare"
	case 1:
		subject = names[0] + " digests"
	case 2:
		subject = names[0] + " and " + names[1] + " digests"
	default:
		subject = strings.Join(names[:len(names)-1], ", ") + ", and " + names[len(names)-1] + " digests"
	}
	switch {
	case rep.SpecConsistent:
		return subject + " agree"
	case approvedAndExecuted(rep):
		return subject + " do not agree, so the change that was approved is not the change that ran"
	default:
		return subject + " do not agree"
	}
}

// approvedAndExecuted reports whether the receipt discloses an approval and the outcome of a run that
// executed, the only case where a spec disagreement means the change that ran is not the change that
// was approved.
func approvedAndExecuted(rep *audit.BundleReport) bool {
	return outcomeName(rep) == "executed" && hasVerdict(rep, "approved")
}

// outcomeName names the verified outcome record the way the spec line reads it: executed for a run
// that ran, and its terminal status for one that ended otherwise, so a rejected run is never called
// executed. It is empty when there is no verified outcome, which the spec check does not compare.
func outcomeName(rep *audit.BundleReport) string {
	if !rep.OutcomePresent || !rep.OutcomeDigestOK {
		return ""
	}
	rec, err := outcome.Parse(rep.OutcomeBody)
	if err != nil || rec.Status == "" {
		return ""
	}
	switch run.Status(rec.Status) {
	case run.StatusSucceeded, run.StatusFailed, run.StatusInterrupted:
		return "executed"
	default:
		return rec.Status
	}
}

// hasVerdict reports whether the receipt discloses a decision with the given verdict.
func hasVerdict(rep *audit.BundleReport, verdict string) bool {
	return slices.ContainsFunc(rep.Decisions, func(d audit.DisclosedDecision) bool {
		return d.Verdict == verdict
	})
}

// printOutcome renders what the run did from the disclosed, digest-verified outcome, so a reader sees
// the result and not only that the record is intact.
func printOutcome(out io.Writer, body []byte) {
	rec, err := outcome.Parse(body)
	if err != nil {
		return
	}
	exit := "none"
	if rec.ExitCode != nil {
		exit = fmt.Sprintf("%d", *rec.ExitCode)
	}
	fmt.Fprintf(out, "  what happened  run %s %s (exit %s)\n", rec.RunID, rec.Status, exit)
	// A record too large to disclose whole was committed and disclosed as its summary, which still
	// names the run, its status, and its spec. Saying so keeps a reader from taking the missing
	// hosts and tasks for a run that had none.
	if o := rec.Oversize; o != nil {
		fmt.Fprintf(out, "  summarized     the record is %d bytes, over the %d disclosed whole, and "+
			"the chain commits its SHA-256 %s\n", o.Size, o.Limit, o.SHA256)
	}
	// An agent's run names the agent, the account it acted under, and who provisioned it, which the
	// record committed with the outcome. Who approved it is on the decisions line.
	if i := rec.Initiator; i != nil {
		fmt.Fprintf(out, "  initiated by   %s (agent)\n", i.InitiatedBy)
		fmt.Fprintf(out, "  bound to       %s\n", valueOr(i.BoundTo, "no account recorded"))
		provisioned := valueOr(i.ProvisionedBy, "not recorded, the token predates issuer records")
		if i.ProvisionedByType != "" {
			provisioned += " (" + i.ProvisionedByType + ")"
		}
		fmt.Fprintf(out, "  provisioned by %s\n", provisioned)
	}
	// A no-change preview and the change itself are the two things a reader must never confuse, and
	// the record distinguishes them. Leaving the mode out made a receipt for a dry run read exactly
	// like a receipt for the real thing. The commit is the content that actually ran.
	// A dry run the gate did not find change free is not a preview, and the receipt must not read
	// like one. What the gate's scan read is part of the record, so the receipt says so too.
	switch {
	case rec.DryRun && !run.ScansChangeFree(rec.DryRunScans):
		fmt.Fprintln(out, "  mode           dry run, but the gate did not find it change free")
	case rec.DryRun:
		fmt.Fprintln(out, "  mode           check mode, so nothing was changed")
	}
	for _, s := range rec.DryRunScans {
		fetch := ""
		if s.Fetch != nil {
			fetch = ", " + s.Fetch.Summary()
		}
		fmt.Fprintf(out, "  dry-run scan   %s version %d, %s, %d files read%s\n", s.Scanner, s.Version,
			s.Classification, len(s.Inputs), fetch)
	}
	for _, why := range run.ScanEntries(rec.DryRunScans) {
		fmt.Fprintf(out, "  not change free %s\n", why)
	}
	if rec.CommitSHA != "" {
		fmt.Fprintf(out, "  commit         %s\n", rec.CommitSHA)
	}
	if rec.SpecDigest != "" {
		fmt.Fprintf(out, "  spec digest    %s\n", rec.SpecDigest)
	}
	// The rules that were in force, which is what makes "nothing stopped this" a statement rather than
	// an absence. A receipt from an install with no rules says so in as many words.
	if set := rec.PolicySet; set != nil {
		if set.Count == 0 {
			fmt.Fprintf(out, "  rules in force none recorded at submit (%s)\n", shortDigest(set.Digest))
		} else {
			fmt.Fprintf(out, "  rules in force %d (%s)\n", set.Count, shortDigest(set.Digest))
			for _, rule := range set.Rules {
				fmt.Fprintf(out, "    - %s\n", rule)
			}
		}
	}
	// What a policy warned about and recorded instead of holding the run. The run went ahead past
	// it, so the receipt says what the warning was rather than leaving it to a server to recall.
	for _, note := range rec.PolicyNotes {
		fmt.Fprintf(out, "  policy note    %s\n", note)
	}
	if rec.Image != "" {
		fmt.Fprintf(out, "  image          %s\n", rec.Image)
	}
	for _, h := range rec.Hosts {
		fmt.Fprintf(out, "  host %-16s %s  ok=%d changed=%d failed=%d unreachable=%d\n",
			h.Host, h.Worst, h.OK, h.Changed, h.Failures, h.Unreachable)
	}
	// A split or pipeline coordinator has no hosts of its own; the execution lives in its children.
	// Not rendering them made the flagship offline artifact read "nothing happened" over a fan-out
	// that ran on real machines, then say VERIFIED, which is exactly the shape a skeptic distrusts.
	for _, c := range rec.Children {
		name := c.Name
		if name == "" && c.Index != nil {
			name = fmt.Sprintf("shard %d", *c.Index)
		}
		exit := "none"
		if c.ExitCode != nil {
			exit = fmt.Sprintf("%d", *c.ExitCode)
		}
		attempt := ""
		if c.Attempt > 1 {
			attempt = fmt.Sprintf(" attempt %d", c.Attempt)
		}
		fmt.Fprintf(out, "  child %-15s %s (exit %s, run %s%s)\n", name, c.Status, exit, c.RunID, attempt)
		if c.BranchTip != "" {
			fmt.Fprintf(out, "    pinned to %s, branch at %s\n", c.PinnedCommit, c.BranchTip)
		}
		if a := c.ApprovalAge; a != nil {
			started := "unknown"
			if a.StartedAt != nil {
				started = a.StartedAt.Format(time.RFC3339)
			}
			fmt.Fprintf(out, "    approved %s, started %s, limit %dh, pinned to %s\n",
				a.ApprovedAt.Format(time.RFC3339), started, a.LimitHours, c.PinnedCommit)
		}
	}
	fmt.Fprintf(out, "  log sha256     %s\n", rec.LogSHA256)
}
