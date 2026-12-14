// Package audit records API mutations: who changed what, when. Reads are free; every
// authenticated write appends an entry, giving operators an ordered trail of configuration and
// execution actions. Entries are linked into a tamper-evident SHA-256 hash chain so an altered or
// deleted entry can be detected.
package audit

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kordloom/loomseal/jcs"

	"github.com/kordloom/switchtender/internal/idgen"
	"github.com/kordloom/switchtender/internal/util"
)

// Entry is one recorded API mutation, linked into a tamper-evident hash chain.
type Entry struct {
	// ID is the unique entry identifier.
	ID string `json:"id"`
	// At is when the mutation happened.
	At time.Time `json:"at"`
	// Actor names who acted: the token label, which for UI sessions carries the username.
	Actor string `json:"actor"`
	// ActorType classifies the actor: human, agent, service, or system. It is committed by the chain
	// link, so a change an AI agent made cannot later be presented as a person's. Empty on an entry
	// recorded before the field existed, which a reader should treat as unstated rather than human.
	ActorType string `json:"actor_type,omitempty"`
	// OnBehalfOf names the account whose authority the actor used, empty when the actor acted as
	// itself. An agent bound to an operator account records the delegation here, so the trail answers
	// who authorized the agent and not only which agent ran.
	OnBehalfOf string `json:"on_behalf_of,omitempty"`
	// Method is the HTTP method.
	Method string `json:"method"`
	// Path is the request path.
	Path string `json:"path"`
	// ContentDigest is the keyed commitment to the canonical, redacted change payload, empty when the
	// request carried no body. It is committed by the chain link, so the trail proves what a change
	// contained and not only that a call was made, and it is keyed by Nonce so it cannot be guessed
	// back to the payload by a holder of an export. See ContentDigestOf for the exact form.
	ContentDigest string `json:"content_digest,omitempty"`
	// Nonce is the random key the ContentDigest commits under, hex encoded, stored beside the entry
	// and never exported. The json:"-" tag is load-bearing: it keeps the nonce out of every bundle,
	// SIEM forward, and evidence document, which is what stops a party holding one of those from
	// recomputing the payload. It is not part of the chain hash; the digest already commits to the
	// nonce's own hash, so a swapped nonce is detectable without the nonce being in the link.
	Nonce string `json:"-"`
	// InstallID names the install whose chain this entry belongs to, and is folded into the
	// entry's link so the link commits to it.
	//
	// A link used to hash the entry's own fields and nothing about who produced them, so a
	// second install could take a published receipt, keep its claims and its genuine
	// third-party timestamp anchor, rewrite the producer block, re-sign, and have a relying
	// party pinning that second key read the first install's history as its own. The tree
	// profile always bound its leaves this way; the linear one is the profile that did not.
	//
	// It is empty on every entry written before the binding existed, and an empty field is
	// omitted from the hashed object, so those entries hash exactly as they always did and no
	// chain needs re-anchoring. They stay liftable, which cannot be fixed after the fact: a
	// link already written commits to what it committed to.
	InstallID string `json:"install_id,omitempty"`
	// Seq is the entry's position in the chain, assigned at append starting at one.
	Seq int64 `json:"seq"`
	// PrevHash is the hash of the entry before this one, empty for the first entry.
	PrevHash string `json:"prev_hash"`
	// Hash commits to this entry's content and PrevHash, so altering any field or reordering the
	// chain breaks verification.
	Hash string `json:"hash"`
}

// Store persists audit entries. Implementations must be safe for concurrent use and must serialize
// appends so the hash chain stays linear.
// InstallBinder is an audit store that can be told which install its chain belongs to, so every
// entry it appends afterward carries that id and is bound by its link.
//
// It is an optional interface rather than part of Store because binding is a property of a running
// install, not of storage: a store opened by a one-off command has no identity loaded and appends
// pre-binding entries, which verify exactly as they always did.
type InstallBinder interface {
	// BindInstall sets the install every later append is stamped with. An empty id unbinds.
	BindInstall(installID string)
}

// InstallReader is an audit store that can say which install its chain belongs to, so a process can
// tell a missing or replaced signing key from a first start before it signs or binds anything.
type InstallReader interface {
	// BoundInstall returns the install id of the newest entry that carries one, or the empty string
	// when no entry does, which is a chain that no install has claimed yet.
	BoundInstall(ctx context.Context) (string, error)
}

type Store interface {
	// Append records one entry, assigning its chain fields from the current head. It refuses an
	// entry for which IsSpanMarker is true with ErrReservedSpan: the marker means "the server
	// minted this beat", so only AppendSpanBeat may write it. It refuses a run's outcome entry, one
	// OutcomeRunID recognizes, with ErrOutcomeRecorded when the chain already holds an outcome for
	// that run, checked under the same serialization as the append, so a run has one outcome entry
	// however many processes try to commit it.
	Append(ctx context.Context, e *Entry) error
	// AppendSpanBeat atomically mints and appends the next span beat: one past the newest
	// well-formed span entry's beat, or beat one when the chain holds none, with count set to how
	// many entries were appended after that span entry (for beat one, every prior entry). The read
	// and the append are one serialized step, since a duplicate or missing beat number fails every
	// bundle built over the chain. It returns the appended entry.
	//
	// A time that does not strictly advance past the newest beat, or that would put the beat behind
	// the chain's newest entry, is refused with ErrClockBehind and nothing is written. A beat's time
	// is a signed claim about when the population was counted, so recording a time the clock did not
	// read would put a false statement in an attestation. A backward clock therefore skips the beat,
	// and the longer interval is reported by a verifier as a gap with its bounds and duration. The
	// beat number is not consumed, so the next accepted beat takes it and the numbering stays
	// contiguous.
	//
	// A zero time asks the store to read its own clock under the append lock, the clock
	// StampAppendTime is given, so no append can land between the reading and the beat.
	AppendSpanBeat(ctx context.Context, at time.Time, cadenceS int) (*Entry, error)
	// SpanBeats returns the newest limit span beat entries, those for which IsSpanMarker is true,
	// answered oldest first so a watcher reads the present end of the stream in chain order. The
	// filter runs store-side so an unauthenticated feed request never loads the whole chain.
	SpanBeats(ctx context.Context, limit int) ([]*Entry, error)
	// List returns up to limit entries, newest first.
	List(ctx context.Context, limit int) ([]*Entry, error)
	// ListWithoutBeats is List leaving out span beats, the entries IsSpanMarker accepts, so a
	// reader of the trail sees the changes rather than a page of heartbeats. The filter runs
	// store-side, so the limit counts only what is returned. A near-miss that wears the span actor
	// and method without a round-tripping path is an ordinary entry and is kept.
	ListWithoutBeats(ctx context.Context, limit int) ([]*Entry, error)
	// Entry returns the entry with this id, read by primary key, or ErrEntryNotFound when the chain
	// holds none. It is how an executor starts a check from a chain entry it was told to expect,
	// rather than from whatever rows it finds.
	Entry(ctx context.Context, id string) (*Entry, error)
	// Chain returns every entry in chain order, oldest first, for verification.
	Chain(ctx context.Context) ([]*Entry, error)
	// ChainScan streams every entry with a sequence above afterSeq in chain order, oldest first,
	// calling fn once per entry, so a long trail can be verified without materializing it and an
	// incremental reader can resume from where it stopped. Zero streams the whole chain. A
	// non-nil error from fn stops the scan and is returned. The entry passed to fn is fn's to
	// keep.
	ChainScan(ctx context.Context, afterSeq int64, fn func(*Entry) error) error
}

// Receipt returns the entry's redeemable seq:link pair, the value the Audit-Receipt header carries
// and the one "switchtender audit receipt" redeems.
func Receipt(e *Entry) string {
	return strconv.FormatInt(e.Seq, 10) + ":" + e.Hash
}

// NewID returns a random audit entry identifier prefixed with "aud_".
func NewID() string {
	return idgen.New("aud_", 6)
}

// EntryHash returns the hex SHA-256 that commits to an entry's content and its PrevHash. The time
// is hashed in the canonical form the stores persist, so a hash computed at append matches one
// recomputed after a database round-trip.
//
// The input is the canonical JSON object of the entry's defined claim fields, empty ones omitted,
// not a fixed list of values in a fixed order. An entry written before an optional field existed
// therefore hashes identically to one that does not use it. The field set is closed for the
// profile: a new bound field takes a successor profile name, which this construction makes cheap,
// since entries lacking the field hash the same under both. The previous construction hashed six
// values positionally, which made even the successor path a breaking revision of every verifier.
//
// A field that is empty is omitted rather than hashed as an empty string, so an entry that predates
// a field is byte-identical to one that simply does not use it.
func EntryHash(e *Entry) string {
	return linkOf(entryClaim(e))
}

// checkedEntryHash is EntryHash for an entry this package did not build, reporting a refusal rather
// than panicking on one it cannot canonicalize.
//
// The producing side controls its entries and a link it cannot compute is a programming fault, so
// EntryHash panics. Verification does not: it recomputes over rows read back from storage, and the
// whole point of that walk is to survive an audit log somebody has interfered with. Two inputs a
// tampered row can carry are refused by JCS rather than serialized, a sequence above 2^53 and text
// that is not valid UTF-8, and on both of them recomputing through EntryHash crashed the caller
// with a stack trace instead of reporting the chain as broken. That turns the detection this
// package exists to provide into a denial of service triggered by the tampering it is meant to
// catch.
func checkedEntryHash(e *Entry) (string, error) {
	return checkedLinkOf(entryClaim(e))
}

// entryClaim builds the claim object for an entry, shared by the panicking and checked hashes so
// the two cannot come to commit to different fields.
func entryClaim(e *Entry) map[string]any {
	return claimObject(e.Seq, e.At.UTC().Format(time.RFC3339Nano),
		e.Actor, e.Method, e.Path, e.PrevHash, e.ActorType, e.OnBehalfOf, e.ContentDigest,
		e.InstallID)
}

// claimObject builds the exact map a chain link is computed over: the fields the link commits to,
// in the shape both EntryHash and bundle verification serialize. Sharing it is what keeps producing
// a link and recomputing one from a bundled claim on a single definition, so they cannot drift.
func claimObject(seq int64, at, actor, method, path, prev, actorType, onBehalfOf, contentDigest,
	installID string) map[string]any {
	claim := map[string]any{"seq": seq, "at": at, "actor": actor, "method": method, "path": path, "prev": prev}
	for key, value := range map[string]string{
		"actor_type": actorType, "on_behalf_of": onBehalfOf, "content_digest": contentDigest,
		"install_id": installID,
	} {
		if value != "" {
			claim[key] = value
		}
	}
	return claim
}

// linkOf serializes a claim object canonically and returns its hex SHA-256, the chain link.
//
// It is for the producing side, where the claim is built from a stored entry whose fields this
// package controls. Serialize then fails only on a value type the map cannot hold, so hashing the
// error text would silently produce a link nothing can reproduce, and an impossible input is a
// programming fault rather than a runtime condition to paper over.
//
// Anything recomputing a link from a document somebody else wrote must use [checkedLinkOf]. The
// values there are not ours: a bundle carrying a sequence above 2^53 is refused by JCS, and this
// function turned that into a panic in the middle of `switchtender verify`, so a hostile receipt
// crashed the verifier with a stack trace instead of being reported as not verified.
func linkOf(claim map[string]any) string {
	link, err := checkedLinkOf(claim)
	if err != nil {
		panic("audit: " + err.Error())
	}
	return link
}

// checkedLinkOf is linkOf for a claim whose values came from outside, reporting a refusal rather
// than panicking on one this package did not build.
func checkedLinkOf(claim map[string]any) (string, error) {
	canonical, err := jcs.Serialize(claim)
	if err != nil {
		return "", fmt.Errorf("canonicalize entry: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// MaxAssembledClaims is how many chain entries one signed document will assemble at once.
//
// A bundle and a receipt are each one signature over every claim they carry, so unlike a streamed
// verification they hold them all in memory together. An audit chain grows for the life of an
// install, a row per mutating request, per webhook fire and per span beat, so an unwindowed export
// assembles the whole history, several times its stored size, on a single request.
//
// The number is what a small box survives, not what the format tolerates. Measured on this code:
// 250,000 entries peak at about 1.7 GB resident and produce an 89 MB artifact, which is an
// out-of-memory kill on the 1 and 2 GB instances this product is sold as running on, reachable by
// one GET. The homepage teaches that exact request as the thing to run against any install, so the
// ceiling has to be a size the advertised install can serve. 25,000 peaks around 243 MB and still
// produces a 12.7 MB document, which is a real evidence artifact by any measure.
//
// It lives here, beside the format, because both documents are bound by it for the same reason and
// both are reachable by a caller below admin. It was a literal retyped in each of them, held
// together by a comment saying they matched, so a re-measurement that moved one would have left the
// other where it was and the endpoint that kept the higher number would still be the kill.
//
// A chain longer than this is not refused, only windowed: the caller names a limit and takes the
// newest slice.
const MaxAssembledClaims = 25_000

// MaxCanonicalDigestBytes is the largest body canonicalized before digesting. A larger body is
// digested as its exact bytes, since parsing a multi-megabyte upload to normalize its key order
// costs more than the comparison it buys.
const MaxCanonicalDigestBytes = 1 << 20

// secretKey reports whether a key's value is secret material, deferring to the one classifier the
// inventory redactor and the run-log masker also use. The digest is stored in the chain and served
// in exports, and a SHA-256 over a low-entropy secret is an offline brute-force target, so a value
// under such a key is replaced before the digest is taken.
func secretKey(key string) bool {
	return util.SecretKey(key)
}

// freeTextSecretKeys hold arbitrary text that can embed a connection secret, so their whole value
// is redacted rather than trusted to key matching. An inventory's content routinely carries an
// ansible_password or an API token in an assignment no JSON key names.
var freeTextSecretKeys = map[string]bool{"content": true}

// urlUserinfo matches the user:password@ credential in a URL-shaped string. A repo or endpoint URL
// can carry an embedded credential, and the digest must not commit it while still showing the host.
var urlUserinfo = regexp.MustCompile(`(?i)([a-z][a-z0-9+.\-]*://)[^/@\s]+@`)

// redactedMarker stands in for a secret value in the digest input. It is a fixed constant so a
// redacted digest is reproducible, and it is not a plausible real value.
const redactedMarker = "«redacted»"

// ContentDigestOf returns the keyed commitment to a change payload and the nonce it is keyed under,
// or empty strings when there is no body. The digest is "sha256s:", the hex SHA-256 of the nonce,
// and the hex HMAC-SHA256 of the canonical redacted payload under the nonce. The caller stores the
// nonce beside the entry and never exports it, and commits the digest into the chain.
//
// A JSON body is redacted and canonicalized before it is committed: the value of any secret-bearing
// key becomes a fixed marker, so the commitment proves the non-secret shape and content of the
// change without carrying the secret. Keying it with a per-entry nonce is what prevents a holder of
// a bundle or a SIEM event, which carry the digest but not the nonce, from guessing a payload whose
// secret slipped past redaction and confirming it by recomputation. A body that is not JSON, or one
// too large to parse economically, is committed as its exact bytes; the mutating endpoints that
// carry a secret all take JSON, and the oversized case is an upload with no secret in it.
//
// A request with no body carries no digest at all rather than the digest of the empty string. Using
// a commitment over "" would make "there was no body" indistinguishable from "the body was empty",
// and an absent field is the honest statement of the first.
func ContentDigestOf(body []byte) (digest, nonce string, err error) {
	if len(body) == 0 {
		return "", "", nil
	}
	input := canonicalForDigest(body)

	// A plain SHA-256 over the redacted body is recomputable by anyone holding it, which is what an
	// export and a SIEM event both carry. That makes a body whose secret slipped past redaction, a
	// secret under a variable name the stem list does not know, an offline guessing target: try a
	// candidate, recompute, compare. Keying the commitment with a fresh random nonce removes that:
	// the digest is HMAC(nonce, body), so guessing the body is useless without the nonce, and the
	// nonce is stored beside the entry and never leaves in a bundle. The nonce's own hash is
	// committed too, so a nonce that was later swapped no longer matches what the chain fixed, which
	// keeps a disclosure honest. See VerifyContentDigest for how a holder of the body and nonce
	// checks one entry without being handed any other.
	return keyedDigestOf(keyedDigestPrefix, input)
}

// keyedDigestPrefix opens the keyed digest form, taken over the body as this package reduces it.
const keyedDigestPrefix = "sha256s:"

// ExactDigestPrefix opens the exact digest form: the keyed commitment taken over a body exactly as
// given, for a body that was reduced before its bytes were fixed and is disclosed in that same
// form.
const ExactDigestPrefix = "sha256e:"

// ExactDigestOf returns the exact-form keyed commitment to body and the nonce it is keyed under:
// "sha256e:", the hex SHA-256 of the nonce, and the hex HMAC-SHA256 of body exactly as given.
//
// It is for a value a receipt discloses beside its digest, such as a run's outcome record. The
// caller reduces the value once, redaction included, then commits and discloses those same bytes,
// so the commitment covers exactly what a reader is shown and any verifier checks it without this
// product's redaction rules, which change between releases. The keyed form reduces what it is
// handed at verification time too, which only this product can repeat. The distinct prefix keeps an
// entry committed this way from being read under the older form, and the reverse.
func ExactDigestOf(body []byte) (digest, nonce string, err error) {
	if len(body) == 0 {
		return "", "", nil
	}
	return keyedDigestOf(ExactDigestPrefix, body)
}

// keyedDigestOf commits input under a fresh random nonce in the form prefix names: the prefix, the
// hex SHA-256 of the nonce, and the hex HMAC-SHA256 of input under the nonce.
func keyedDigestOf(prefix string, input []byte) (digest, nonce string, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	nonceHash := sha256.Sum256(raw[:])
	mac := hmac.New(sha256.New, raw[:])
	mac.Write(input)
	return prefix + hex.EncodeToString(nonceHash[:]) + ":" + hex.EncodeToString(mac.Sum(nil)),
		hex.EncodeToString(raw[:]), nil
}

// CanonicalRedacted reduces a JSON body to its canonical redacted bytes, the exact form every
// digest in this package commits to. It is exported for values that are disclosed beside their
// digest, such as a run's spec in a receipt, so the discloser can never hand out bytes the
// redaction did not pass over.
//
// It carries no size bailout, and that is what separates it from the digest path below. Digesting
// can afford one: committing to an enormous body whole discloses nothing about it. Disclosure
// cannot. A body too large to canonicalize is a body the redaction never read, so handing it back
// publishes in the clear the exact values the caller asked to have removed. Every failure here is
// an error instead, and a caller that cannot prove a body was redacted withholds it.
func CanonicalRedacted(body []byte) ([]byte, error) {
	value, err := jcs.Parse(body)
	if err != nil {
		return nil, fmt.Errorf("%w: this body is not JSON, so no redaction passed over it", ErrRedactParse)
	}
	value = redactSecrets(value)
	if canonical, err := jcs.Serialize(value); err == nil {
		return canonical, nil
	}
	marshaled, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("%w: the redacted body will not re-encode", ErrRedactEncode)
	}
	return marshaled, nil
}

// UnkeyedDigestOf returns "sha256:" plus the hex SHA-256 of the canonical redacted body. It is for
// values disclosed beside their digest, where recomputability by any holder is the point. A value
// that stays undisclosed gets the keyed ContentDigestOf instead, so it cannot be guessed offline.
func UnkeyedDigestOf(body []byte) string {
	sum := sha256.Sum256(canonicalForDigest(body))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// UnkeyedDigestOfReduced returns "sha256:" plus the hex SHA-256 of body exactly as given. It is for
// a body that is already the canonical redacted form CanonicalRedacted produces and is disclosed in
// that same form, such as a run's spec: the digest then covers exactly the bytes a reader is shown.
//
// It exists because UnkeyedDigestOf reduces its input, and reducing an already-reduced body redacts
// it a second time. Redaction is not idempotent: a value the first pass masks to a marker can leave
// the second pass matching from the marker to the end of the line, so R2 = redact(redact(raw))
// drops text that R1 = redact(raw) kept. Digesting R2 while disclosing R1 meant the digest did not
// cover the disclosed bytes and, worse, two specs differing only in that dropped tail collapsed
// onto one digest. That is a tamper gate a changed command walks straight through, so the spec is
// digested by this function over the exact bytes it discloses instead.
func UnkeyedDigestOfReduced(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// canonicalForDigest reduces a request body to the bytes the digest commits to: the redacted,
// canonical JSON when it parses, or the raw body when it is too large to canonicalize economically.
// A body that parses is never digested raw, so a secret the redaction removed is not committed by a
// re-encoding failure falling back to the original bytes. A value JCS cannot canonicalize falls
// back to a plain deterministic JSON encoding of the same redacted tree, and a tree that will not
// encode at all reduces to the marker.
//
// The size bailout is safe here and only here: a digest of an oversized body discloses nothing,
// while CanonicalRedacted, whose bytes are published, refuses rather than skipping the redaction.
func canonicalForDigest(body []byte) []byte {
	if len(body) > MaxCanonicalDigestBytes {
		return body
	}
	canonical, err := CanonicalRedacted(body)
	switch {
	case err == nil:
		return canonical
	case errors.Is(err, ErrRedactEncode):
		// The tree was redacted and then would not encode. Falling back to the body it was parsed
		// from would commit the secrets the redaction had just removed, so the marker stands in.
		return []byte(redactedMarker)
	default:
		return body // Not JSON: there is no tree to redact and the digest discloses nothing.
	}
}

// VerifyContentDigest reports whether body, under nonce, is the change committed by digest. It is how
// a party handed one entry's body and nonce proves that entry without being shown any other: the body
// is redacted and canonicalized the same way it was at record time, and the keyed commitment is
// recomputed. It accepts the legacy unkeyed form so an entry written before the nonce existed still
// verifies from the body alone. A digest in the exact form is checked over body exactly as given,
// since that form commits bytes that were reduced before they were fixed.
func VerifyContentDigest(digest, nonce string, body []byte) bool {
	if strings.HasPrefix(digest, ExactDigestPrefix) {
		return verifyKeyed(digest, ExactDigestPrefix, nonce, body)
	}
	input := canonicalForDigest(body)
	switch {
	case strings.HasPrefix(digest, keyedDigestPrefix):
		return verifyKeyed(digest, keyedDigestPrefix, nonce, input)
	case strings.HasPrefix(digest, "sha256:"):
		sum := sha256.Sum256(input)
		return hmac.Equal([]byte("sha256:"+hex.EncodeToString(sum[:])), []byte(digest))
	default:
		return false
	}
}

// VerifyCanonicalDigest reports whether canonical, the exact bytes a disclosure is checked over, is
// what digest committed, with no reduction applied: the keyed or the exact form over canonical, or
// the unkeyed form over canonical. It is the check an open verifier makes of a disclosed record, by
// the bytes it carries rather than by this product's redaction rules, so a receipt that passes here
// passes there.
func VerifyCanonicalDigest(digest, nonce string, canonical []byte) bool {
	switch {
	case strings.HasPrefix(digest, keyedDigestPrefix):
		return verifyKeyed(digest, keyedDigestPrefix, nonce, canonical)
	case strings.HasPrefix(digest, ExactDigestPrefix):
		return verifyKeyed(digest, ExactDigestPrefix, nonce, canonical)
	case strings.HasPrefix(digest, "sha256:"):
		sum := sha256.Sum256(canonical)
		return hmac.Equal([]byte("sha256:"+hex.EncodeToString(sum[:])), []byte(digest))
	default:
		return false
	}
}

// verifyKeyed checks a keyed digest in the form prefix names: the nonce must hash to the digest's
// first part, and the HMAC-SHA256 of input under the nonce must be its second.
func verifyKeyed(digest, prefix, nonce string, input []byte) bool {
	parts := strings.Split(strings.TrimPrefix(digest, prefix), ":")
	if len(parts) != 2 {
		return false
	}
	raw, err := hex.DecodeString(nonce)
	if err != nil || len(raw) == 0 {
		return false
	}
	nonceHash := sha256.Sum256(raw)
	if !hmac.Equal([]byte(hex.EncodeToString(nonceHash[:])), []byte(parts[0])) {
		return false
	}
	mac := hmac.New(sha256.New, raw)
	mac.Write(input)
	return hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(parts[1]))
}

// redactSecrets walks a parsed JSON value and returns it with every secret removed: the value of a
// secret-bearing key becomes the marker, a free-text secret field's string value is replaced whole,
// and any URL credential in a string leaf is stripped to its host. Replacing rather than deleting
// keeps the digest sensitive to whether a secret field was present while never committing what it
// held. It returns the value so a scrubbed string leaf propagates to its parent.
func redactSecrets(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			switch {
			case secretKey(key):
				v[key] = redactedMarker
			case freeTextSecretKeys[strings.ToLower(key)]:
				if _, isString := child.(string); isString {
					v[key] = redactedMarker
				} else {
					v[key] = redactSecrets(child)
				}
			default:
				v[key] = redactSecrets(child)
			}
		}
		return v
	case []any:
		for i, child := range v {
			v[i] = redactSecrets(child)
		}
		return v
	case string:
		// A string leaf is scanned for an assignment of its own, not only for credentials in a URL. A
		// run's variables are strings, and a variable holding a command line holds whatever that command
		// line holds: an extra var named deploy_cmd whose value ran psql with an inline password kept the
		// password, and this record is what the signed receipt discloses to an outside auditor. The
		// inventory redactor already read these assignments, so the same string was masked in an
		// inventory and shipped verbatim in a receipt. Both go through the one reading of them now.
		out, _ := util.RedactAssignments(v, redactedMarker)
		return urlUserinfo.ReplaceAllString(out, "$1"+redactedMarker+"@")
	default:
		return v
	}
}

// AsStored returns a copy of e as Link stores it: its hashed text escaped and its time truncated
// to microseconds, with no chain field filled. A caller that commits to an entry before it is
// appended commits to this form, the one the chain holds afterward. Link applies exactly this, so
// the two cannot drift. The escape is not idempotent, so it applies to an entry not yet appended.
func AsStored(e *Entry) *Entry {
	cp := *e
	// The text fields are escaped before anything commits to them, so the stored entry is valid
	// UTF-8 and no two distinct requests can share a chain link. See escapeInvalidUTF8.
	cp.Actor = escapeInvalidUTF8(cp.Actor)
	cp.Method = escapeInvalidUTF8(cp.Method)
	cp.Path = escapeInvalidUTF8(cp.Path)
	// The fields added after the first release are escaped on the same terms. An actor type or a
	// delegated account carrying a raw invalid byte would otherwise hash to a value a verifier
	// reading decoded JSON could not reproduce, which is the hole escapeInvalidUTF8 exists to close.
	// The digest is generated hex and cannot carry one, so it is left alone.
	cp.ActorType = escapeInvalidUTF8(cp.ActorType)
	cp.OnBehalfOf = escapeInvalidUTF8(cp.OnBehalfOf)
	// The install id is left alone on the same grounds as the digest. It is minted as "in_" plus
	// hex, and the one path that does not mint it reads it out of a JSON file, which cannot yield
	// an invalid byte either. Escaping it would only risk rewriting a percent somebody put there.
	// The recorded time is truncated to microseconds before anything hashes it.
	//
	// The chain profile permits nanoseconds, but a link is only useful if an independent verifier
	// can recompute it, and most languages carry time at microsecond precision: Python's datetime,
	// which the reference verifier normalizes through, silently drops the last three digits and then
	// computes a different link. Linux reports nanosecond-granular wall clocks, so in practice
	// almost every entry recorded there would hash to a value no third party could reproduce, which
	// is the whole point of the chain. macOS reports microseconds, which is why this was invisible
	// in testing.
	//
	// Microseconds are ample for an audit timestamp, and truncating here rather than at emit keeps
	// the stored entry and any bundle built from it committing to the same instant.
	//
	// LoomSeal v0.2.1 made this defensive rather than load-bearing: the profile now hashes the
	// stored time bytes instead of parsing and re-serializing them, so a nanosecond entry verifies
	// too. It stays because a relying party may be holding an older copy of the reference verifier,
	// and because a microsecond timestamp survives every language a third party might check it in.
	cp.At = cp.At.Truncate(time.Microsecond)
	return &cp
}

// Link normalizes e's hashed text, then fills its chain fields from prev, the current head of the
// chain, or a genesis link when prev is nil. A store calls it once per append while holding the
// append lock, so the chain stays linear and the entry it persists is the entry that was hashed.
// BindEntryInstall stamps an entry with the install its chain belongs to, leaving an entry that
// already names one alone. It must run before Link, since the id is folded into the hash. It is
// exported for the store implementations, which live in their own packages.
func BindEntryInstall(e *Entry, installID string) {
	if e != nil && e.InstallID == "" {
		e.InstallID = installID
	}
}

func Link(prev, e *Entry) {
	*e = *AsStored(e)
	if prev != nil {
		e.Seq = prev.Seq + 1
		e.PrevHash = prev.Hash
	} else {
		e.Seq = 1
		e.PrevHash = ""
	}
	e.Hash = EntryHash(e)
}

// StampAppendTime gives an entry its recorded time at the moment the chain assigns its position,
// and keeps that time from going backwards against the entry before it.
//
// A caller that already chose a time in the past keeps it: the demo backdates a whole seeded
// history on purpose, and a span beat's time is a signed claim about when the clock was read. A
// zero time means "now", which is what every server request passes, and stamping it here rather
// than in the handler is what makes the recorded time and the sequence agree.
//
// They did not agree. The handler read the clock, then the store took its mutex and assigned the
// sequence, so under ordinary concurrency two requests could be stamped in one order and sequenced
// in the other: the trail held entries whose recorded time preceded the entry before them, on an
// install where no clock moved and nothing was tampered with. The chain still recomputed, because
// the link commits to the time it was given, so this never showed as a break. It showed as an audit
// trail that reads as though it were edited.
//
// now is the store's clock, read under the append lock: the process clock for the in-memory and
// SQLite stores, and the database's clock on PostgreSQL, the one clock every replica sharing a
// chain agrees on. A caller-chosen time later than now is held to now. Every caller that chooses a
// time reads it from its own clock, and a replica whose clock ran half an hour fast committed its
// outcome half an hour in the future. The pin below then dragged every later entry, from every
// replica, forward to that time, so an anchor a correct timestamp authority took over the next head
// was refused for preceding the entry it covers, and every bundle drawn from the chain failed.
func StampAppendTime(prev, e *Entry, now time.Time) {
	if e.At.IsZero() || e.At.After(now) {
		e.At = now
	}
	// The pin applies to every entry, a caller-chosen time included. Two servers appending to one
	// chain each read their own wall clock, and a decision stamped on a fast replica followed by
	// an outcome stamped on a slow one recorded an approval that postdates the run it released:
	// verification then reports the gate as bypassed, permanently, over an honest approval. A
	// chosen time earlier than the head is exactly that inversion, so it is pinned forward; the
	// one writer whose time is a signed claim that must never be adjusted, the span beat, refuses
	// behind-clock appends before reaching here and is never clamped. Equal times are fine and
	// ordinary at clock granularity.
	//
	// The pin has a ceiling. A head ahead of now is what a store clock that stepped backward leaves,
	// and holding entries at the head absorbs a step of up to MaxTimeAhead. A head further ahead
	// than that is not followed: the entry is recorded at the ceiling, and the inversion is reported
	// by a verifier as a time problem, which is honest, rather than dated in a future no clock read.
	if prev != nil && e.At.Before(prev.At) {
		e.At = prev.At
		if ceiling := now.Add(MaxTimeAhead); e.At.After(ceiling) {
			e.At = ceiling
		}
	}
}

// MaxTimeAhead is the furthest an entry's recorded time may run ahead of the clock of the store
// that appends it, which only the pin against the head ever does.
//
// It stays well inside AnchorClockSkew, the allowance a verifier gives a timestamp authority whose
// time precedes the entry it covers. An anchor a correct authority takes over any head therefore
// verifies, with the rest of the allowance left for the authority's own clock.
const MaxTimeAhead = 2 * time.Minute

// AnchorClockSkew is how far a timestamp authority's time may precede the entry an anchor covers
// before the anchor is refused. A token commits to a link that hashes the entry's own time, so an
// authority cannot honestly have signed it earlier. Both clocks are real and neither is
// authoritative, so a few minutes are allowed and a backdated month is not, the same allowance
// the reference verifier applies.
const AnchorClockSkew = 5 * time.Minute

// Verify walks entries in chain order, oldest first, and reports whether the whole chain is intact.
// When it is broken it returns the one-based position of the first entry whose sequence, link, or
// hash does not check out. An entry with no hash breaks the chain, so a blanked entry cannot hide
// from verification. It requires the slice to start at genesis; use VerifyRange for part of a
// chain.
func Verify(entries []*Entry) (ok bool, brokeAt int) {
	v := NewChainScanner(true)
	for _, e := range entries {
		v.Feed(e)
	}
	ok, brokeAt, _ = v.Result()
	return ok, brokeAt
}

// VerifyRange walks a contiguous slice of the chain, oldest first, and reports whether it is
// internally sound: every hash recomputes over the entry's own content, every sequence follows its
// predecessor, and every link names the entry before it. When it is broken it returns the one-based
// position of the first entry that does not check out.
//
// Unlike Verify it does not require the slice to begin at genesis, so a bundle covering part of a
// chain can be checked. The first entry is the only one whose predecessor is not present, and it
// still constrains: sequence one is the one entry in a chain with nothing before it, so it must
// carry no previous link, and any other first entry must carry one. A bundle that gets this wrong
// is rejected by an independent verifier, which is the worst place to find out.
func VerifyRange(entries []*Entry) (ok bool, brokeAt int) {
	v := NewChainScanner(false)
	for _, e := range entries {
		v.Feed(e)
	}
	ok, brokeAt, _ = v.Result()
	return ok, brokeAt
}
