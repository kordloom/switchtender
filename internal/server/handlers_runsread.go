package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/dispatch"
	"github.com/kordloom/switchtender/internal/event"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/review"
	"github.com/kordloom/switchtender/internal/run"
	"github.com/kordloom/switchtender/internal/schedule"
	"github.com/kordloom/switchtender/internal/scrub"
	"github.com/kordloom/switchtender/internal/template"
)

// listRunsResponse wraps a run list. The envelope leaves room for pagination fields later.
type listRunsResponse struct {
	// Runs is the ordered list of runs.
	Runs []*run.Run `json:"runs"`
	// Count is the number of runs returned.
	Count int `json:"count"`
	// Summary is the run totals across every page, for the summary cards.
	Summary runSummary `json:"summary"`
	// HasMore reports whether another page follows this one.
	HasMore bool `json:"has_more"`
	// NextOffset is where the next page starts. For a caller grants place no restriction on it is
	// the store's own ordering. For a caller whose list is filtered row by row it counts only rows
	// that caller may read, on the way in and on the way out: a store offset sent to that caller
	// minus the rows it was given counted the runs it was refused, and so did every has_more.
	NextOffset int `json:"next_offset"`
	// Partial reports that a filtered list stopped at its walk bound before it found the end, so
	// has_more is false because the server stopped looking, not because no run follows.
	Partial bool `json:"partial,omitempty"`
}

// runSummary is the per-status rollup of all top-level runs, shown as cards above the list.
type runSummary struct {
	// Total is the number of top-level runs.
	Total int `json:"total"`
	// Succeeded is how many finished successfully.
	Succeeded int `json:"succeeded"`
	// Failed is how many failed.
	Failed int `json:"failed"`
	// Active is how many are running or pending.
	Active int `json:"active"`
	// AwaitingApproval is how many are held at the approval gate, the number the overview leads
	// with: it is the governance story in one figure.
	AwaitingApproval int `json:"awaiting_approval"`
	// Scope says what these numbers cover: "install" for every run on the install, "visible" when
	// grants restrict this caller and the counts cover only the runs on this page. A caller who is
	// shown a subset must not read it as a total, and the interface labels the cards from this.
	Scope string `json:"scope,omitempty"`
}

// summarize folds status counts into the summary the runs view shows.
func summarize(counts map[run.Status]int) runSummary {
	s := runSummary{}
	for status, n := range counts {
		s.Total += n
		switch status {
		case run.StatusSucceeded:
			s.Succeeded += n
		case run.StatusFailed:
			s.Failed += n
		case run.StatusRunning, run.StatusPending:
			s.Active += n
		case run.StatusPendingApproval:
			s.AwaitingApproval += n
		}
	}
	return s
}

// eventsResponse wraps a run's structured events.
type eventsResponse struct {
	// Events is the ordered list of events.
	Events []event.Event `json:"events"`
	// Count is the number of events returned.
	Count int `json:"count"`
	// NextAfter is the sequence cursor to pass back as ?after= to page the events that
	// follow this batch. It is the last event's Seq, or the requested after when empty.
	NextAfter int64 `json:"next_after"`
}

// shardsResponse wraps a parent run's shard runs.
type shardsResponse struct {
	// Shards is the ordered list of shard runs.
	Shards []*run.Run `json:"shards"`
	// Count is the number of shards returned.
	Count int `json:"count"`
}

// stepsResponse wraps a pipeline run's step runs.
type stepsResponse struct {
	// Steps is the ordered list of step runs.
	Steps []*run.Run `json:"steps"`
	// Count is the number of steps returned.
	Count int `json:"count"`
}

// fieldedTokens splits a query into terms, keeping a double-quoted value together with the key it
// belongs to. Splitting on spaces alone made every multi-word value unaddressable: an approval
// rule is named in prose, so held_by:"prod terraform destroy" fell apart into free text and the
// deep link from a policy row could never say which rule it meant.
func fieldedTokens(q string) []string {
	var tokens []string
	var cur strings.Builder
	inQuote := false
	for _, r := range q {
		switch {
		case r == '"':
			inQuote = !inQuote
		case r == ' ' && !inQuote:
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

// parseFieldedQuery splits a search string into fielded terms and free text. status:, tool:,
// source:, actor:, host:, task:, worker:, and held_by: fill their filters, label:key=value matches a run
// label, and everything else stays free text. A value holding spaces is double-quoted. Explicit
// query parameters win over fielded terms.
func parseFieldedQuery(q string, filter *run.ListFilter) {
	var free []string
	for _, token := range fieldedTokens(q) {
		key, value, ok := strings.Cut(token, ":")
		if !ok || value == "" {
			free = append(free, token)
			continue
		}
		switch strings.ToLower(key) {
		case "status":
			if filter.Status == "" {
				filter.Status = strings.ToLower(value)
			}
		case "tool":
			if filter.Tool == "" {
				filter.Tool = run.NormalizeTool(value)
			}
		case "source":
			filter.Source = strings.ToLower(value)
		case "actor":
			filter.Actor = value
		case "from":
			// The object that fired the run: a template or schedule id.
			filter.SourceID = value
		case "host":
			filter.Host = value
		case "task":
			// The task a run ran, resolved through its stored task summaries. Task names are not
			// on the run row, so free text cannot reach them: the Task trends page linked a plain
			// search and got nothing back on every row.
			filter.Task = value
		case "worker":
			// The executor that claimed the run, so a worker's row opens the work it did.
			filter.ClaimedBy = value
		case "held_by":
			// The approval rule that held the run. The stored field is historical, so pair it with
			// status:pending_approval to see only what the rule is holding now.
			filter.HeldBy = value
		case "label":
			if lk, lv, ok := strings.Cut(value, "="); ok && lk != "" {
				filter.LabelKey, filter.LabelValue = lk, lv
			} else {
				free = append(free, token)
			}
		default:
			free = append(free, token)
		}
	}
	filter.Query = strings.Join(free, " ")
}

// defaultRunsPage is the page size when a runs listing names none, and maxRunsPage is the largest
// page a caller can request, so one request can never materialize the whole run history.
const (
	defaultRunsPage = 200
	maxRunsPage     = 1000
)

// runsWalk is the shape of the walk a filtered run list takes through the store: the size of each
// store page and how many pages it reads before it stops. Production passes maxRunsPage and
// runsReadWalkPages. A test passes a small walk to the handler rather than bending a shared value,
// the same reason derivedReadFilterIn takes its window as an argument.
type runsWalk struct {
	pageSize int
	pages    int
}

// walkRuns reads store pages from the start in the list's order and returns the page of rows keep
// accepts, with offset and limit counted in accepted rows only. hasMore is true only when one more
// accepted row exists. partial is true when the walk reached its bound before the store ran out.
//
// A store offset is never taken from or given to the caller. Paging the store and filtering after
// handed back a next_offset whose distance from the rows returned was the number of rows the caller
// was refused, which counted another tenant's runs, and a filter narrowed that count to the runs
// matching any status or term the caller chose to probe with.
func walkRuns(ctx context.Context, store run.Store, filter run.ListFilter, limit, offset int,
	walk runsWalk, keep func(*run.Run) bool) (page []*run.Run, hasMore, partial bool, err error) {
	skipped := 0
	page = make([]*run.Run, 0, min(limit, walk.pageSize))
	for p := range walk.pages {
		rows, lerr := store.ListPage(ctx, filter, walk.pageSize, p*walk.pageSize)
		if lerr != nil {
			return nil, false, false, lerr
		}
		for _, rn := range rows {
			if !keep(rn) {
				continue
			}
			if skipped < offset {
				skipped++
				continue
			}
			if len(page) == limit {
				return page, true, false, nil
			}
			page = append(page, rn)
		}
		if len(rows) < walk.pageSize {
			return page, false, false, nil
		}
	}
	return page, false, true, nil
}

// shownMaskByte stands in for each mask marker when a search term is matched against what a caller
// is shown. A term never holds it, so a term matches neither the marker's own letters nor text that
// straddles a masked value.
const shownMaskByte = "\x00"

// matchesShown reports whether a lowercased search term matches the run as the response would show
// it to the caller in ctx, built by the same functions the response uses, across run.SearchFields.
func matchesShown(ctx context.Context, rn *run.Run, term string) bool {
	if strings.Contains(term, shownMaskByte) {
		return false
	}
	for _, field := range run.SearchFields(scrubbedRun(ctx, maskRun(rn))) {
		if strings.Contains(strings.ToLower(strings.ReplaceAll(field, scrub.Marker, shownMaskByte)), term) {
			return true
		}
	}
	return false
}

// listRunsHandler returns a page of runs newest first, bounded even when no limit is given.
//
// The page is filtered to what the caller may read. Fetching one run already checked that, but the
// list did not, so under strict grants a caller who was refused a run by id could still read it, and
// everything on it, by listing. A run carries extra vars, a command line, and credential ids, so the
// list leaked more than the object it was listing.
func listRunsHandler(store run.Store, authz *authorizer, log *zap.Logger) http.HandlerFunc {
	return listRunsHandlerWalk(store, authz, log, runsWalk{pageSize: maxRunsPage,
		pages: runsReadWalkPages})
}

// listRunsHandlerWalk is listRunsHandler with the filtered walk's shape passed in.
func listRunsHandlerWalk(store run.Store, authz *authorizer, log *zap.Logger,
	walk runsWalk) http.HandlerFunc {
	if store == nil {
		panic("server: listRunsHandler: Store required")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		limit := queryInt(r, "limit")
		if limit <= 0 {
			// An explicit zero asks for everything, capped at the hard page bound so the promise
			// stays honest; an absent limit gets the smaller default.
			limit = defaultRunsPage
			if r.URL.Query().Get("limit") != "" {
				limit = maxRunsPage
			}
		}
		limit = min(limit, maxRunsPage)
		offset := queryInt(r, "offset")
		filter := run.ListFilter{
			// Normalized like the fielded status: term; a mixed-case value silently matched nothing.
			Status:      strings.ToLower(r.URL.Query().Get("status")),
			OldestFirst: r.URL.Query().Get("order") == "oldest",
		}
		parseFieldedQuery(r.URL.Query().Get("q"), &filter)
		if tool := r.URL.Query().Get("tool"); tool != "" {
			filter.Tool = run.NormalizeTool(tool)
		}
		if after, err := time.Parse(time.RFC3339, r.URL.Query().Get("after")); err == nil {
			filter.After = after
		}
		if before, err := time.Parse(time.RFC3339, r.URL.Query().Get("before")); err == nil {
			filter.Before = before
		}
		// The status totals and the paging below both turn on whether grants restrict this caller.
		// derivedReadFilter opens with the same question, so the two cannot disagree about which
		// callers are filtered.
		keep, restricted, err := runReadPredicate(r.Context(), authz)
		if err != nil {
			log.Error("server: read filter: " + err.Error())
			respondError(w, log, http.StatusInternalServerError, "could not list runs")
			return
		}
		// A caller below admin is shown each run's command masked, so a free-text term has to match
		// what that caller is shown, not the stored text, or a run's presence answers whether its
		// secret starts with the letters in the term. The store still narrows by the raw term first:
		// masking replaces a value and leaves every other byte alone, so a term that matches the
		// shown text outside a mask matches the raw text too.
		term := strings.ToLower(strings.TrimSpace(filter.Query))
		searchShown := term != "" && !isAdmin(r.Context())
		var (
			runs       []*run.Run
			hasMore    bool
			partial    bool
			nextOffset int
		)
		if restricted || searchShown {
			test := keep
			if searchShown {
				test = func(rn *run.Run) bool {
					return keep(rn) && matchesShown(r.Context(), rn, term)
				}
			}
			runs, hasMore, partial, err = walkRuns(r.Context(), store, filter, limit, offset, walk, test)
			nextOffset = offset + len(runs)
		} else {
			// Nothing is filtered out of this caller's list, so one store page is the answer and its
			// offsets are the store's own.
			runs, err = store.ListPage(r.Context(), filter, limit, offset)
			hasMore = len(runs) == limit
			nextOffset = offset + len(runs)
		}
		if err != nil {
			log.Error("server: list runs: " + err.Error())
			respondError(w, log, http.StatusInternalServerError, "could not list runs")
			return
		}
		counts, err := store.RunStatusCounts(r.Context())
		if err != nil {
			log.Error("server: run status counts: " + err.Error())
			respondError(w, log, http.StatusInternalServerError, "could not list runs")
			return
		}
		// The status totals are an install-wide aggregate, so they go only to a caller grants place
		// no read restriction on.
		//
		// Withholding them from a caller who can read NOTHING was the old rule, and it left the
		// leak it was written to close: a viewer restricted to one organization could read some runs,
		// which satisfied the test, and then received counts covering every organization on the
		// install. One number is enough to publish another tenant's volume.
		summary := runSummary{}
		switch {
		case !restricted:
			summary = summarize(counts)
			summary.Scope = "install"
		case len(runs) > 0:
			// Restricted, but reading something. The cards stay populated from what this caller can
			// actually see, rather than going blank or quoting the install's totals.
			visible := make(map[run.Status]int, len(runs))
			for _, rn := range runs {
				visible[rn.Status]++
			}
			summary = summarize(visible)
			summary.Scope = "visible"
		}
		respondJSON(w, log, http.StatusOK, listRunsResponse{
			Runs:       scrubbedRuns(r.Context(), maskRuns(runs)),
			Count:      len(runs),
			Summary:    summary,
			HasMore:    hasMore,
			NextOffset: nextOffset,
			Partial:    partial,
		}, wantsPretty(r))
	}
}

// getRunHandler returns a single run by id. A pull request review plan also carries what its pull
// request was last told, read from reports, so a forge failure being retried shows on the run, and a
// run waiting for approval carries how far its branch has moved past the commit it is pinned to and,
// for a workflow, how long the approval lasts.
func getRunHandler(store run.Store, checkouts dispatch.CheckoutReader, authz *authorizer,
	log *zap.Logger, reports review.Store, facts approvalFactReader) http.HandlerFunc {
	if store == nil {
		panic("server: getRunHandler: Store required")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		got, err := store.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			if errors.Is(err, run.ErrNotFound) {
				respondError(w, log, http.StatusNotFound, "run not found")
				return
			}
			log.Error("server: get run: " + err.Error())
			respondError(w, log, http.StatusInternalServerError, "could not get run")
			return
		}
		if authorizeRunAccess(w, r, authz, log, got) {
			return
		}
		// Grade the run's blast radius so an approver sees the risk without opening the log, and
		// grade whether it can be taken back, which risk does not answer.
		risk := run.AssessRisk(got)
		got.Risk = &risk
		ev := reversibilityEvidence(r.Context(), store, checkouts, got)
		undo := run.AssessReversibilityFrom(got, ev)
		got.Reversibility = &undo
		state := pullRequestReport(r.Context(), reports, got, log)
		var told approvalFacts
		if got.Status == run.StatusPendingApproval {
			told = facts.read(r.Context(), got)[got.ID]
		}
		if state == nil && told == (approvalFacts{}) {
			respondRun(w, r, log, http.StatusOK, got)
			return
		}
		respondJSON(w, log, http.StatusOK, runDetail{Run: scrubbedRun(r.Context(), maskRun(got)),
			PullRequestReport: state, BranchGap: told.gap,
			ApprovalMaxAgeHours: told.maxAgeHours}, wantsPretty(r))
	}
}

// runDetail is one run as its detail endpoint answers it, with what is known about the run and is not
// part of its record.
type runDetail struct {
	*run.Run
	// PullRequestReport is what the plan's pull request was last told, and the forge failure a
	// report is retrying, if any.
	PullRequestReport *review.ReportState `json:"pull_request_report,omitempty"`
	// BranchGap is how far the project's branch has moved past the commit the run is pinned to, set
	// while the run waits for approval.
	BranchGap *project.BranchGap `json:"branch_gap,omitempty"`
	// ApprovalMaxAgeHours is how many hours after its approval a waiting workflow's first step may
	// still start, absent for any other run and when the project sets no limit.
	ApprovalMaxAgeHours int `json:"approval_max_age_hours,omitempty"`
}

// pullRequestReport returns what review plan rn's pull request was last told, or nil for a run
// that is not a review plan, has no record, or whose record cannot be read. A read failure is
// logged and leaves the run itself to answer, since the run is what the caller asked for.
func pullRequestReport(ctx context.Context, reports review.Store, rn *run.Run,
	log *zap.Logger) *review.ReportState {
	if reports == nil || rn.Source != review.Source {
		return nil
	}
	rec, err := reports.Get(ctx, rn.ID)
	if err != nil {
		if !errors.Is(err, review.ErrRecordNotFound) {
			log.Warn("server: read a review plan's report: "+err.Error(),
				zap.String("run_id", rn.ID))
		}
		return nil
	}
	return rec.State()
}

// runShardsHandler returns the shard runs of a parent run.
func runShardsHandler(store run.Store, authz *authorizer, log *zap.Logger) http.HandlerFunc {
	if store == nil {
		panic("server: runShardsHandler: Store required")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		rn, err := store.Get(r.Context(), id)
		if errors.Is(err, run.ErrNotFound) {
			respondError(w, log, http.StatusNotFound, "run not found")
			return
		}
		if err != nil {
			log.Error("server: list shards: " + err.Error())
			respondError(w, log, http.StatusInternalServerError, "could not list shards")
			return
		}
		if authorizeRunAccess(w, r, authz, log, rn) {
			return
		}
		shards, err := store.Shards(r.Context(), id)
		if err != nil {
			log.Error("server: list shards: " + err.Error())
			respondError(w, log, http.StatusInternalServerError, "could not list shards")
			return
		}
		respondJSON(w, log, http.StatusOK,
			shardsResponse{Shards: scrubbedRuns(r.Context(), maskRuns(shards)), Count: len(shards)},
			wantsPretty(r))
	}
}

// runStepsHandler returns the step runs of a pipeline run.
func runStepsHandler(store run.Store, authz *authorizer, log *zap.Logger) http.HandlerFunc {
	if store == nil {
		panic("server: runStepsHandler: Store required")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		rn, err := store.Get(r.Context(), id)
		if errors.Is(err, run.ErrNotFound) {
			respondError(w, log, http.StatusNotFound, "run not found")
			return
		}
		if err != nil {
			log.Error("server: list steps: " + err.Error())
			respondError(w, log, http.StatusInternalServerError, "could not list steps")
			return
		}
		if authorizeRunAccess(w, r, authz, log, rn) {
			return
		}
		steps, err := store.Steps(r.Context(), id)
		if err != nil {
			log.Error("server: list steps: " + err.Error())
			respondError(w, log, http.StatusInternalServerError, "could not list steps")
			return
		}
		respondJSON(w, log, http.StatusOK,
			stepsResponse{Steps: scrubbedRuns(r.Context(), maskRuns(steps)), Count: len(steps)},
			wantsPretty(r))
	}
}

// runLogsHandler returns a run's captured output as plain text.
func runLogsHandler(store run.Store, authz *authorizer, log *zap.Logger) http.HandlerFunc {
	if store == nil {
		panic("server: runLogsHandler: Store required")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		rn, gerr := store.Get(r.Context(), id)
		if errors.Is(gerr, run.ErrNotFound) {
			respondError(w, log, http.StatusNotFound, "run not found")
			return
		}
		if gerr != nil {
			log.Error("server: get run log: " + gerr.Error())
			respondError(w, log, http.StatusInternalServerError, "could not get run log")
			return
		}
		if authorizeRunAccess(w, r, authz, log, rn) {
			return
		}
		// A caller that only wants the end of the log says so, and only the end crosses the network.
		//
		// The run detail pane shows the last 256 KB and got there by downloading the whole log into
		// the browser and slicing it: a 213 MB log meant 213 MB over the wire and through the tab to
		// display a quarter of a megabyte of it. The tail is accumulated in a bounded buffer here, so
		// the control plane's memory stays bounded too, which is the property the chunked read was
		// written for in the first place.
		tail := tailBytes(r.URL.Query().Get("tail"))
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if tail == 0 {
			w.WriteHeader(http.StatusOK)
		}
		var (
			after     int64
			atLineEnd = true
			ring      *tailBuffer
		)
		if tail > 0 {
			ring = newTailBuffer(tail)
		}
		for {
			chunks, err := store.LogAfter(r.Context(), id, after, streamBatch)
			if err != nil {
				// The status line is already out, so a reader would otherwise receive a short log
				// that reads like the whole one. The log has a recorded digest to check a copy
				// against, which the event export does not, but the download should still say so
				// itself. The marker takes a line of its own so it is never read as part of
				// whatever the playbook was printing when the store went away.
				log.Error("server: get run log: " + err.Error())
				if !atLineEnd {
					if _, werr := w.Write([]byte("\n")); werr != nil {
						return
					}
				}
				writeExportSentinel(w, log, "the log store failed part way through this download")
				return
			}
			for _, c := range chunks {
				after = c.Seq
				if ring != nil {
					ring.write(c.Data)
				} else if _, err := w.Write(c.Data); err != nil {
					log.Error("server: write run log: " + err.Error())
					return
				}
				if len(c.Data) > 0 {
					atLineEnd = c.Data[len(c.Data)-1] == '\n'
				}
			}
			if len(chunks) < streamBatch {
				if ring != nil {
					// The store sequence the tail ends at, so a live view resumes its stream there:
					// the text holds every chunk up to it and none past it, so nothing is repeated
					// and nothing written in between is skipped.
					w.Header().Set("Switchtender-Log-Seq", strconv.FormatInt(after, 10))
					// The reader is told what they are looking at rather than left to assume the
					// log begins where the pane does.
					if omitted := ring.omitted(); omitted > 0 {
						w.Header().Set("Switchtender-Log-Truncated", "1")
						w.Header().Set("Switchtender-Log-Omitted-Bytes", strconv.FormatInt(omitted, 10))
					}
					w.WriteHeader(http.StatusOK)
					if _, err := w.Write(ring.bytes()); err != nil {
						log.Error("server: write run log tail: " + err.Error())
					}
				}
				return
			}
		}
	}
}

// scrubbedRun masks secret-shaped assignments in a run's command and launch variables for any caller
// below admin, the same rule the inventory list already follows.
//
// A run carried both verbatim on every read. The receipt scrubs them, the dossier scrubs them, the
// change register scrubs them, the webhook notification scrubs them, and the inventory list scrubs
// its own equivalents, so an operator reasonably concluded the product scrubs inline secrets. The
// run record did not, which made the read-only viewer role, the one an outside auditor is given,
// the single surface that showed a password in the clear.
//
// Only the assignments are masked, not the command, so an operator still reads what a run did. An
// admin sees the original: they hold every credential on the install already, and redacting for the
// person who maintains it only obstructs them, which is the reasoning redactInventories records.
func scrubbedRun(ctx context.Context, rn *run.Run) *run.Run {
	if isAdmin(ctx) {
		return rn
	}
	return redactRunCommand(rn)
}

// scrubbedTemplate masks secret-shaped assignments in a template's command, its launch variables
// and each of its steps, for any caller below admin, the same rule scrubbedRun follows.
//
// A template is where a run's command comes from. LaunchOptions copies the command, the variables
// and the steps verbatim onto every run it fires, so the bytes the run scrub hides were being
// served unchanged from the template beside it: the viewer refused a password in a run read the
// same password in the template that launches it, in the next request. Masking the notification
// targets was the only scrub a template had.
func scrubbedTemplate(ctx context.Context, t *template.Template) *template.Template {
	if t == nil {
		return nil
	}
	if t == nil || isAdmin(ctx) {
		return t
	}
	cp := *t
	cp.Command = templateCommandScrubber(ctx).Scrub(t.Command)
	cp.ExtraVars = templateVarsScrubber(ctx).Scrub(t.ExtraVars)
	cp.Steps = stepsScrubber(ctx).Scrub(t.Steps)
	return &cp
}

// scrubbedTemplates applies scrubbedTemplate across a list response.
func scrubbedTemplates(ctx context.Context, list []*template.Template) []*template.Template {
	out := make([]*template.Template, len(list))
	for i, t := range list {
		out[i] = scrubbedTemplate(ctx, t)
	}
	return out
}

// respondTemplate writes one template back to a caller, masked and scrubbed for who they are.
func respondTemplate(w http.ResponseWriter, r *http.Request, log *zap.Logger, code int,
	t *template.Template) {
	respondJSON(w, log, code, scrubbedTemplate(r.Context(), maskTemplate(t)), wantsPretty(r))
}

// scrubbedSchedule masks secret-shaped assignments in a schedule's pipeline steps for any caller
// below admin, the same rule scrubbedRun and scrubbedTemplate follow.
//
// A schedule that fires a pipeline carries each step's whole script, and a crontab import produces
// these by the hundred, each holding a command line somebody wrote. The run scrub and the template
// scrub both reach those bytes; the schedule read did not, so the operator refused a command in a
// run read the same command in the schedule that fires it.
func scrubbedSchedule(ctx context.Context, sc *schedule.Schedule) *schedule.Schedule {
	if sc == nil {
		return nil
	}
	if sc == nil || isAdmin(ctx) {
		return sc
	}
	cp := *sc
	cp.Steps = stepsScrubber(ctx).Scrub(sc.Steps)
	return &cp
}

// scrubbedSchedules applies scrubbedSchedule across a list response.
func scrubbedSchedules(ctx context.Context, list []*schedule.Schedule) []*schedule.Schedule {
	out := make([]*schedule.Schedule, len(list))
	for i, sc := range list {
		out[i] = scrubbedSchedule(ctx, sc)
	}
	return out
}

// respondSchedule writes one schedule back to a caller, scrubbed for who they are.
func respondSchedule(w http.ResponseWriter, r *http.Request, log *zap.Logger, code int,
	sc *schedule.Schedule) {
	respondJSON(w, log, code, scrubbedSchedule(r.Context(), sc), wantsPretty(r))
}

// respondRun writes one run back to a caller, masked and scrubbed for who they are. Every handler
// that returns a single run goes through it.
//
// The scrub reached the read handlers only. Every handler that creates a run returns the run as
// well, and those returned it verbatim, so one run came back masked from a GET and in the clear
// from the button that made it, to the same caller in the same session. Wherever the spec was not
// the caller's to begin with that is the disclosure the scrub exists to stop: a retry, a relaunch,
// a rerun, a template launch, a trigger fire and an approval all hand back a run somebody else
// composed. It is one helper rather than a rule to remember, so the handler written next cannot be
// the one that forgets.
func respondRun(w http.ResponseWriter, r *http.Request, log *zap.Logger, code int, rn *run.Run) {
	respondJSON(w, log, code, scrubbedRun(r.Context(), maskRun(rn)), wantsPretty(r))
}

// scrubbedRuns applies scrubbedRun across a list response.
func scrubbedRuns(ctx context.Context, list []*run.Run) []*run.Run {
	out := make([]*run.Run, len(list))
	for i, rn := range list {
		out[i] = scrubbedRun(ctx, rn)
	}
	return out
}

// maxLogTail bounds what one request may ask to keep in memory while it finds the end of a log.
const maxLogTail = 4 << 20

// tailBytes reads the tail parameter, returning zero for a request that wants the whole log.
func tailBytes(raw string) int {
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return min(n, maxLogTail)
}

// tailBuffer keeps the last n bytes written to it and counts what it dropped, so a caller asking
// for the end of a very long log never holds more than n bytes anywhere.
type tailBuffer struct {
	// buf holds at most n bytes, the most recent ones.
	buf []byte
	// n is the cap.
	n int
	// dropped counts bytes discarded from the front.
	dropped int64
}

// newTailBuffer returns a buffer keeping the last n bytes.
func newTailBuffer(n int) *tailBuffer {
	return &tailBuffer{buf: make([]byte, 0, n), n: n}
}

// write appends data, discarding from the front once the cap is reached.
func (t *tailBuffer) write(data []byte) {
	if len(data) >= t.n {
		t.dropped += int64(len(t.buf)) + int64(len(data)-t.n)
		t.buf = append(t.buf[:0], data[len(data)-t.n:]...)
		return
	}
	if over := len(t.buf) + len(data) - t.n; over > 0 {
		t.dropped += int64(over)
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, data...)
}

// bytes returns the kept tail.
func (t *tailBuffer) bytes() []byte { return t.buf }

// omitted reports how many bytes were dropped from the front.
func (t *tailBuffer) omitted() int64 { return t.dropped }

// reversibilityEvidence gathers what can be known about whether a run can be taken back.
//
// Two sources, both optional. The per host outcome of a finished run answers whether anything
// actually changed, which no prediction can. The playbook and what it pulls in answer what an
// Ansible run would do, which the command line cannot because an Ansible run has no command. They
// are read the way the gate reads them, from the project checkout at the commit the run is tied to,
// so the grade an approver sees is the grade the rule was checked against.
//
// Every failure here is silent on purpose, because a grade is an aid to an approver and a missing
// file is a reason to grade with less rather than to refuse to answer.
func reversibilityEvidence(ctx context.Context, store run.Store, checkouts dispatch.CheckoutReader,
	r *run.Run) run.ReversibilityEvidence {
	var ev run.ReversibilityEvidence
	if r.Status.Terminal() {
		ev.Hosts = finishedHosts(ctx, store, r)
	}
	ev.Playbook = dispatch.ScanRunPlaybook(r, checkouts)
	return ev
}

// finishedHosts returns the per host outcomes of a finished run, gathered from its shards or steps
// when it is a split or a pipeline, and nil when any part of it reported none.
//
// A parent stores no host rows of its own, because the work ran in its children. Reading the parent
// alone found nothing, so a split that changed nothing graded costly while the same playbook run
// unsplit graded reversible. A child that is unfinished or reported no hosts leaves the outcome
// unknown, and an unknown outcome must not read as a clean one, so the grade then rests on what the
// run declares instead.
func finishedHosts(ctx context.Context, store run.Store, r *run.Run) []run.HostSummary {
	hosts, err := store.RunHostSummaries(ctx, r.ID)
	if err != nil {
		return nil
	}
	children, err := childRuns(ctx, store, r)
	if err != nil {
		return nil
	}
	for _, child := range children {
		if !child.Status.Terminal() {
			return nil
		}
		reported, err := store.RunHostSummaries(ctx, child.ID)
		if err != nil || len(reported) == 0 {
			return nil
		}
		hosts = append(hosts, reported...)
	}
	return hosts
}
