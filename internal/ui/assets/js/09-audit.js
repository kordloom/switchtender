// auditCollections maps the first path segment to what one of its members is called, so a recorded
// request reads as the change it made rather than as the route that made it.
const auditCollections = {
	runs: "run", templates: "template", projects: "project", inventories: "inventory",
	credentials: "credential", schedules: "schedule", users: "user", policies: "approval policy",
	"inventory-sources": "inventory source", pipelines: "pipeline", grants: "grant",
	teams: "team", orgs: "organization", tokens: "API token", triggers: "webhook trigger",
	hooks: "webhook", restore: "restore", backup: "backup", import: "import",
};

// auditVerbs maps an HTTP method to what was asked for, in the words somebody reading an audit uses.
//
// The verbs are attempt-shaped because the entry is. The chain records the request before the
// handler runs, deliberately, so a refusal is on the record rather than vanishing. Past-tense verbs
// described that as an accomplished fact: a fresh install whose first requests were refused with 409
// and 400 read "Created credential, Created project, Created inventory" on the evidence page while
// the credentials, projects and inventories pages each said there were none. The two surfaces
// contradicted each other on the install where it is easiest to notice.
const auditVerbs = { POST: "Create", PUT: "Update", PATCH: "Update", DELETE: "Delete" };

// auditActions names the trailing path segments that are the change itself rather than a field of
// one, so a release reads as a release instead of as an update to the run it released.
const auditActions = {
	approve: "Approved", reject: "Rejected", cancel: "Canceled", stop: "Stopped",
	rerun: "Reran", retry: "Retried", launch: "Launched", trigger: "Triggered",
	"rotate-secret": "Rotated the secret on", reconcile: "Reconciled drift on",
};

// auditCLI names what a command-line change did. These arrive with a CLI method and a /cli path.
const auditCLI = {
	restore: "Restored this install from a backup",
	backup: "Took a backup",
	"audit/anchor": "Anchored the audit chain",
	"import/apply": "Applied an import",
};

// auditSurveyReason reads the tail a refusal for an unanswered survey carries, the word survey and
// then the questions, comma separated, from index i of parts, and says it as a clause. It is empty
// for any other tail, so a refusal recorded for another reason reads as the refusal alone.
function auditSurveyReason(parts, i) {
	if (parts[i] !== "survey") {
		return "";
	}
	const names = parts.slice(i + 1).join("/").split(",").filter(Boolean);
	if (names.length === 0) {
		return "";
	}
	return names.length === 1
		? ": the required survey question " + names[0] + " had no answer"
		: ": the required survey questions " + names.join(", ") + " had no answer";
}

// auditChange turns a recorded method and path into a sentence.
//
// The chain hashes the actor, the method, and the path, because those are what the server knows for
// certain at the moment it allows a request, and a stored description could drift from what actually
// happened. That makes the raw pair the truth and a poor thing to read: an auditor should not have
// to join two columns and know REST to learn that a template was deleted. The sentence is derived
// here for reading, beside the pair it came from, and never in place of it.
function auditChange(method, path) {
	// A span beat carries its count and cadence as a query on its path. That is not a segment, and
	// read as one it put "beat 17?count=0&cadence_s=300" into the sentence.
	const clean = String(path || "").replace(/\?.*$/, "").replace(/^\/v1/, "").replace(/^\//, "");
	const parts = clean.split("/").filter(Boolean);
	if (parts.length === 0) {
		return "";
	}
	if (parts[0] === "cli") {
		const rest = parts.slice(1).join("/");
		return auditCLI[rest] || "Ran " + rest.replace(/[/-]/g, " ") + " from the command line";
	}
	if (parts[0] === "hooks") {
		// A review trigger records what it did with one pull request: planned it, refused it, or
		// reported back to it. Read as a fire, a refused fork looked like a change that ran.
		if (parts[2] === "review" && parts[3]) {
			const pr = "pull request " + parts[3];
			if (parts[4] === "planned") return "Planned " + pr + " from a review trigger";
			if (parts[4] === "refused") return "Refused to plan " + pr + auditSurveyReason(parts, 5);
			if (parts[4] === "report") return "Reported the plan to " + pr;
		}
		// A delivery refused before anything fired, such as for a survey nobody was there to
		// answer, is not a fire and must not read as one.
		if (parts[2] === "refused") {
			return "Refused to fire webhook trigger " + parts[1] + auditSurveyReason(parts, 3);
		}
		return "Fired a webhook trigger";
	}
	// The chain's own entry kinds read as sentences, not as lowercase path fragments: a decision
	// binding a spec, a schedule firing, and a run's committed outcome are the entries an auditor
	// reads first.
	if (method === "DECISION") {
		const verdict = parts[parts.length - 1];
		const runID = parts[1] || "";
		if (verdict === "approved") return "Approved run " + runID + ", binding its spec digest";
		if (verdict === "rejected") return "Rejected run " + runID;
		return "Decided run " + runID;
	}
	if (method === "SCHEDULE") {
		if (parts[2] === "refused") {
			return "Schedule " + (parts[1] || "") + " refused to fire" + auditSurveyReason(parts, 3);
		}
		return "Schedule " + (parts[1] || "") + " fired";
	}
	// A token issuance names the run, the credential, and the key that signed the token, which is
	// the fact an auditor reads it for.
	if (method === "TOKEN") {
		return "Issued an identity token for run " + (parts[1] || "") + " under credential " +
			(parts[3] || "") + ", signed by key " + (parts[5] || "");
	}
	if (parts[0] === "federation" && parts[1] === "keys" && parts[2] === "rotate") {
		return parts[3] === "emergency"
			? "Emergency rotation, every other federation signing key removed"
			: "Rotated the federation signing key, the new key signing in 24 hours";
	}
	// What happened to a decision's reason after the decision: a correction appended to it, or a
	// redaction that removed its text, which names why and never what it held.
	if (method === "REASON") {
		const runID = parts[1] || "";
		const at = parts.indexOf("reason_redacted");
		if (at >= 0) {
			return "Redacted a reason on run " + runID + " (" +
				String(parts[at + 1] || "").replace(/_/g, " ") + ")";
		}
		return "Added a correction to a decision on run " + runID;
	}
	// A span beat is the chain attesting that it was alive and unbroken across an interval, which
	// is why the newest rows on a quiet install are all beats. The generic fallthrough rendered
	// them "SPAN on span", so the first three rows of the tamper-evident page read as a bug.
	if (method === "SPAN") {
		const beat = parts[1] || "";
		const cadence = /cadence_s=(\d+)/.exec(String(path || ""));
		const every = cadence ? " covering the previous " + fmtSeconds(Number(cadence[1])) : "";
		return "Attested the chain was unbroken through beat " + beat + every;
	}
	if (method === "RUN") {
		return "Run " + (parts[1] || "") + " finished " +
			String(parts[parts.length - 1] || "").replace(/_/g, " ");
	}
	if (parts[0] === "auth") {
		return parts.includes("acs") || parts.includes("callback") || parts.includes("login")
			? "Signed in" : "Changed authentication";
	}
	const noun = auditCollections[parts[0]] || parts[0].replace(/-/g, " ");
	// A trailing action is the change, not a field of one.
	if (parts.length > 2) {
		const tail = parts[parts.length - 1];
		const action = auditActions[tail];
		return action
			? action + " " + noun + " " + parts[1]
			: tail.replace(/-/g, " ") + " on " + noun + " " + parts[1];
	}
	const verb = auditVerbs[String(method || "").toUpperCase()];
	if (!verb) {
		return String(method || "") + " on " + noun;
	}
	return parts.length === 2 ? verb + " " + noun + " " + parts[1] : verb + " " + noun;
}

// auditChangeCell renders the sentence, linking the object it names to the page that shows it.
function auditChangeCell(method, path) {
	const cell = td("");
	const text = auditChange(method, path);
	const idMatch = text.match(/\b([a-z]{3,4}_[a-z0-9_]+)\b/);
	if (!idMatch) {
		cell.textContent = text;
		return cell;
	}
	const id = idMatch[1];
	const prefix = Object.keys(auditObjectPages).find((k) => id.startsWith(k));
	if (!prefix) {
		cell.textContent = text;
		return cell;
	}
	const before = text.slice(0, idMatch.index);
	const after = text.slice(idMatch.index + id.length);
	cell.appendChild(document.createTextNode(before));
	const a = document.createElement("a");
	a.href = prefix === "run_" ? auditObjectPages[prefix] + id : auditObjectPages[prefix];
	a.textContent = id;
	a.dataset.tip = "Open the " + (auditCollections[String(path).split("/")[2]] || "object")
		+ " this entry changed";
	cell.appendChild(a);
	cell.appendChild(document.createTextNode(after));
	return cell;
}

// loadAudit fills the audit table with the trail, newest first, showing each entry's chain hash.
// auditPathCell renders an audit path with any run reference linked to its run page.
function auditPathCell(path) {
	const cell = td("", "mono");
	for (const part of String(path || "").split(/(run_[a-z0-9]+)/)) {
		if (/^run_[a-z0-9]+$/.test(part)) {
			const a = document.createElement("a");
			a.href = "/ui/runs/" + part;
			a.textContent = part;
			cell.appendChild(a);
		} else if (part) {
			cell.appendChild(document.createTextNode(part));
		}
	}
	return cell;
}

// AUDIT_PAGE is how many entries the audit table asks the server for. The answer carries has_more
// when the trail runs past it, which is the only thing that tells this page it is holding a page
// rather than the whole trail.
const AUDIT_PAGE = 500;

// markTrailTruncated says on the page that the table is one page of the trail, and turns off the
// table exports. A CSV or JSON taken from a cut table is an audit artifact that looks complete and
// says nothing about the changes it left out, so the button is refused rather than answered with a
// partial file. The signed export beside it still covers the whole chain.
function markTrailTruncated(shown) {
	const table = document.querySelector("main.content table.runs");
	if (table && !document.getElementById("audit-truncated")) {
		const notice = document.createElement("div");
		notice.id = "audit-truncated";
		notice.className = "trail-notice";
		notice.textContent = "Showing the " + shown + " most recent entries. The trail holds more "
			+ "than this, so the table exports are off. Use Export signed for the whole chain.";
		const anchor = table.closest(".list-scroll") || table;
		anchor.parentNode.insertBefore(notice, anchor);
	}
	for (const btn of document.querySelectorAll("button.table-export")) {
		btn.disabled = true;
		btn.dataset.tip = "Off: this table shows only the newest " + shown
			+ " entries, so the export would leave the rest out. Use Export signed.";
	}
}

// wireAuditBeats sets the Show span beats toggle from the address bar and reloads the page with the
// other choice when it changes, and returns whether beats are shown. They are hidden by default.
//
// An install with span beats on writes one every cadence, and the table showed every row it was
// handed, so on the demo the first page was ninety heartbeats and the changes a reader came to see
// sat below them. The server leaves the beats out, so the page size and the truncation notice
// still count only rows the table holds. The choice lives in the address so a link keeps it.
function wireAuditBeats(params) {
	const show = params.get("beats") === "1";
	const toggle = document.getElementById("audit-beats");
	if (toggle && !toggle.dataset.wired) {
		toggle.dataset.wired = "1";
		toggle.checked = show;
		toggle.addEventListener("change", () => {
			const next = new URLSearchParams(location.search);
			if (toggle.checked) next.set("beats", "1");
			else next.delete("beats");
			const qs = next.toString();
			location.href = location.pathname + (qs ? "?" + qs : "");
		});
	}
	return show;
}

async function loadAudit() {
	try {
		// A ?q= arrival is a search, usually a run id from the run page's Audit trail button, so
		// the page asks for the server's maximum window instead of its display default: a run
		// older than the default page filtered to an empty table with nothing explaining why.
		const params = new URLSearchParams(location.search);
		const preset = params.get("q");
		const keepSeq = params.get("seq");
		const showBeats = wireAuditBeats(params);
		const data = await getJSON("/audit?limit=" + (preset || keepSeq ? 1000 : AUDIT_PAGE) +
			(showBeats ? "" : "&exclude_beats=true"));
		const entries = data.entries || [];
		if (entries.length === 0) {
			showEmpty(showBeats ? "No audit entries yet. Every change is recorded here."
				: "No changes recorded yet. Every change is recorded here. Span beats are hidden, " +
					"and Show span beats lists them.");
			return;
		}
		const tbody = document.getElementById("audit");
		for (const e of entries) {
			const tr = document.createElement("tr");
			tr.appendChild(td(String(e.seq)));
			tr.appendChild(tdTime(e.at));
			tr.appendChild(td(e.actor || "-"));
			tr.appendChild(td(e.actor_type || "-"));
			tr.appendChild(td(e.on_behalf_of || "-"));
			tr.appendChild(auditChangeCell(e.method, e.path));
			tr.appendChild(td(e.method, "mono"));
			tr.appendChild(auditPathCell(e.path));
			// The cell shows a prefix a person can compare; the export carries the whole hash,
			// which is the value a verifier actually needs.
			const hashCell = td((e.hash || "").slice(0, 12), "mono");
			hashCell.dataset.export = e.hash || "";
			tr.appendChild(hashCell);
			inspectable(tr, "Chain entry " + e.seq, [
				{ label: "Sequence", value: String(e.seq) },
				{ label: "At", value: e.at },
				{ label: "Actor", value: e.actor },
				{ label: "Actor type", value: e.actor_type },
				{ label: "On behalf of", value: e.on_behalf_of },
				{ label: "Request", value: auditChange(e.method, e.path) },
				{ label: "Method", value: e.method },
				{ label: "Path", value: e.path, block: true },
				{ label: "Content digest", value: e.content_digest, block: true },
				{ label: "Entry hash", value: e.hash, block: true, copy: true },
				{ label: "Previous hash", value: e.prev_hash, block: true },
			]);
			// The text filter runs over a row's rendered text, and a run's creation entry names no
			// run id anywhere in it. Its sequence is the only handle, so the row carries it where
			// the filter can see it and a link arriving with ?seq= keeps that row alongside the
			// ones the id does match.
			if (keepSeq && String(e.seq) === keepSeq) {
				tr.dataset.keep = "1";
			}
			tbody.appendChild(tr);
		}
		setStatus("");
		document.querySelector("table.runs").hidden = false;
		showListControls();
		if (data.has_more) {
			markTrailTruncated(entries.length);
			if (preset) {
				const notice = document.getElementById("audit-truncated");
				if (notice) {
					notice.textContent += " A search only covers this window, so older entries " +
						"mentioning \"" + preset + "\" may exist beyond it. A run's receipt " +
						"(switchtender receipt) carries its own chain entries whole.";
				}
			}
		}
	} catch (e) {
		setStatus("Failed to load the audit trail: " + e.message);
	}
}

// PRICING_URL is the price list a licensing refusal names. Its presence in a 403 is what tells a
// licensing refusal apart from a role refusal, which must never be shown as an offer.
const PRICING_URL = "https://switchtender.com/pricing";

// renderLicensedFeature reports a paid feature as an offer rather than as a breakage, with the
// pricing link as a link.
//
// A Community reader pressing Evidence pack got a muted line reading "Could not build the evidence
// pack:" followed by the licensing sentence and a bare pricing URL they had to select and copy.
// The feature worked exactly as designed; only the rendering said otherwise, and it turned the one
// upsell on this page into a bug report.
function renderLicensedFeature(message) {
	const el = document.getElementById("status");
	if (!el) return;
	el.className = "muted";
	el.textContent = "";
	const url = PRICING_URL;
	const text = String(message || "").replace(url, "").trim();
	el.appendChild(document.createTextNode(text.endsWith(".") ? text + " " : text + ". "));
	const link = document.createElement("a");
	link.href = url;
	link.target = "_blank";
	link.rel = "noopener";
	link.textContent = "See what Team includes";
	el.appendChild(link);
	el.hidden = false;
}

// renderVerifyVerdict states what the verify pass actually found. The server checks two independent
// things and the badge used to report one of them: whether every link recomputes, and whether the
// chain still satisfies the anchors recorded over it.
//
// Collapsing both into one sentence produced two wrong answers. An unsatisfied anchor, which is how a
// truncated tail is caught, was reported as "Tampered at entry 0", naming a position that does not
// exist and sending the reader to look for an alteration that never happened, while the server's own
// diagnosis of which anchor and why was dropped. And a chain that has never been anchored was called
// "Chain verified", contradicting the dossier drawn from the same chain, which tells the auditor that
// nothing outside this install fixes its position. A hash chain cannot detect its own truncation: a
// prefix of a valid chain is a valid chain. Saying so is the difference between evidence and a claim.
function renderVerifyVerdict(badge, r) {
	const v = chainVerdict(r);
	badge.className = "chip " + v.level;
	badge.textContent = v.badge;
	setStatus(v.detail);
}

// chainVerdict reads one answer from GET /v1/audit/verify into the verdict every page shows for it:
// a level (ok, warn, or failed), the audit page's badge text, a short phrase for the overview tile,
// and the sentence that says what was and was not checked.
//
// The overview tile and the audit page read the same endpoint and used to reach their own verdicts.
// The tile said "verified" in green whenever the links recomputed, ignoring anchors, while the audit
// page warned that the same chain was not anchored. An unsatisfied anchor, which the server reports
// as ok false with no broken entry, read "Chain BROKEN at 0" on the tile while the audit page said an
// anchor was unsatisfied. A reader who sees two pages disagree about the evidence cannot tell which
// one to believe, so both take their words and their color from here.
function chainVerdict(r) {
	// Zero entries recompute trivially. Reporting that as a verification handed a reader on a fresh
	// install the product's headline claim, proven, about an empty chain, and the prose overwrote
	// the "No audit entries yet" card that was the page's only guidance.
	if (r.count === 0) {
		return {
			level: "warn",
			badge: "Nothing on the chain yet",
			short: "nothing on the chain yet",
			detail: "The chain is empty, so there is nothing to verify. The first change this install " +
				"is asked to make lands here, and verifying then says something.",
		};
	}
	if (r.ok && r.anchored > 0) {
		return {
			level: "ok",
			badge: "Chain verified: " + r.count + " " + plural(r.count, "entry", "entries") + ", " +
				r.anchored + " " + plural(r.anchored, "anchor", "anchors") + " held",
			short: "verified",
			detail: "Every entry recomputes and the chain still satisfies every anchor recorded over it.",
		};
	}
	if (r.ok) {
		// Intact but unanchored: the strongest true statement is that nothing was altered, and that
		// nothing outside this install can vouch for what is missing from the end.
		return {
			level: "warn",
			badge: "Chain intact: " + r.count + " " + plural(r.count, "entry", "entries") +
				", not anchored",
			short: "intact, not anchored",
			detail: "Every entry recomputes, so nothing in the trail was altered. Nothing outside this " +
				"install fixes where the trail ends, though, and a hash chain cannot detect its own " +
				"truncation: dropping entries from the end leaves a chain that still verifies. Run " +
				"switchtender audit anchor to fix the current head somewhere this install cannot " +
				"rewrite.",
		};
	}
	if (r.broke_at > 0) {
		return {
			level: "failed",
			badge: "Tampered at entry " + r.broke_at,
			short: "tampered at entry " + r.broke_at,
			detail: "Entry " + r.broke_at + " does not recompute, so the trail was altered at or " +
				"before it. Every entry after it is unreliable. Preserve the database and compare it " +
				"against the most recent signed bundle or anchor.",
		};
	}
	const problems = r.anchor_problems || [];
	const one = problems.length === 1;
	return {
		level: "failed",
		badge: one ? "An anchor is unsatisfied" : problems.length + " anchors are unsatisfied",
		short: one ? "an anchor is unsatisfied" : problems.length + " anchors are unsatisfied",
		detail: "Every entry recomputes, but the chain no longer satisfies " +
			(one ? "an anchor" : "anchors") + " recorded over it, which is how a missing tail shows " +
			"up: " + (problems.length ? problems.join("; ") : "the server gave no detail") + ".",
	};
}

// renderBundleRefusal states why no bundle could be published, in the words the verify verdict
// already uses.
//
// A refusal here is not a download that failed. It is this install reporting that its own chain does
// not hold, which is the one finding the audit page exists to be able to surface. Rendering it as
// "Could not build the bundle" filed the product's central alarm under the same sentence as a
// dropped connection, and dropped the server's coordinates for where the break is. The server sends
// the same coordinates GET /v1/audit/verify reports, so the two answers say the same thing.
function renderBundleRefusal(badge, r) {
	if (badge) {
		badge.hidden = false;
		badge.className = "chip failed";
		badge.textContent = r.broke_at > 0
			? "Tampered at entry " + r.broke_at
			: "The chain no longer satisfies its anchors";
	}
	if (r.reason === "chain_break") {
		setStatus("No bundle was published. Entry " + r.broke_at + " does not recompute" +
			(r.broke_seq ? " (sequence " + r.broke_seq + ")" : "") + ", so the trail was altered at " +
			"or before it and every entry after it is unreliable. Signing a bundle over it would " +
			"attest to entries this install cannot stand behind. Preserve the database and compare " +
			"it against the most recent signed bundle or anchor.");
		return;
	}
	if (r.reason === "anchor_unsatisfied") {
		const problems = r.anchor_problems || [];
		setStatus("No bundle was published. Every entry recomputes, but the chain no longer satisfies " +
			(problems.length === 1 ? "an anchor" : "anchors") + " recorded over it, which is how a " +
			"missing tail shows up: " +
			(problems.length ? problems.join("; ") : "the server gave no detail") + ".");
		return;
	}
	setStatus("No bundle was published: " + (r.error || "the chain could not be bundled") + ".");
}

// renderAuditForAdminsOnly explains the audit page to a session below admin, which the server refuses
// every read on this page. The page used to verify on open regardless, so an operator who followed a
// link here was greeted by a red "Verify failed: forbidden" badge, which reads as a broken chain, and
// a bundle button that failed the same way.
function renderAuditForAdminsOnly() {
	for (const id of ["audit-badge", "audit-verify", "audit-bundle", "audit-register", "audit-register-view"]) {
		const el = document.getElementById(id);
		if (el) el.hidden = true;
	}
	showEmpty("The audit trail is readable by admins. A run you launched carries its own evidence " +
		"and signed receipt on its page.");
}

// REGISTER_TIER_TIP explains why the change register carries a Team mark wherever it is offered.
const REGISTER_TIER_TIP = "The last 90 days as a change register, the evidence a compliance " +
	"review samples from. Per-run proofs, anchoring and verification stay free; this packaging is Team.";

// downloadEvidencePack fetches the period's change register document and hands it to the browser as
// a file. The Audit page's Evidence pack button and the register page's Download document button
// both call it, so the file saved from either page is the same document.
async function downloadEvidencePack(button) {
	button.disabled = true;
	try {
		const text = await (await fetchAuthed("/audit/register")).text();
		downloadBlob("switchtender-change-register.html", "text/html", text);
	} catch (err) {
		if (err.status === 403) {
			renderLicensedFeature(err.message);
		} else {
			setStatus("Could not build the evidence pack: " + err.message);
		}
	} finally {
		button.disabled = false;
	}
}

// wireAudit hooks the audit page's three buttons and marks its register link. Verify recomputes the
// chain and shows a badge, the evidence pack renders the period's change register, the link opens
// that register as a page, and bundle downloads a signed LoomSeal bundle anyone can verify offline
// with an open verifier.
function wireAudit() {
	const badge = document.getElementById("audit-badge");
	const runVerify = async () => {
		badge.hidden = false;
		badge.className = "chip none";
		badge.textContent = "Verifying...";
		try {
			renderVerifyVerdict(badge, await getJSON("/audit/verify"));
		} catch (err) {
			badge.className = "chip failed";
			badge.textContent = "Verify failed: " + err.message;
		}
	};
	const verify = document.getElementById("audit-verify");
	if (verify) {
		verify.addEventListener("click", runVerify);
	}
	// The chain verifies itself the moment the page opens. Tamper evidence shown only after a
	// button press read as a log that merely claims integrity; the page's whole point is that the
	// claim is checked, so the verdict leads instead of waiting to be asked for.
	if (badge) {
		runVerify();
	}
	const reg = document.getElementById("audit-register");
	if (reg) {
		markTier(reg, "Team", REGISTER_TIER_TIP);
		reg.addEventListener("click", () => downloadEvidencePack(reg));
	}
	// The same register, read on screen rather than saved, beside the button that downloads it.
	const view = document.getElementById("audit-register-view");
	if (view) {
		markTier(view, "Team", REGISTER_TIER_TIP);
	}
	const bundle = document.getElementById("audit-bundle");
	if (bundle) {
		bundle.dataset.tip = "Download the signed LoomSeal bundle: the whole chain and its anchors in one file, verifiable offline with an open tool and no trust in this server";
		bundle.addEventListener("click", async () => {
			bundle.disabled = true;
			try {
				// The bundle is signed bytes served as-is. It is fetched as raw text and downloaded
				// unchanged, never parsed and re-encoded, because re-encoding would change the bytes the
				// signature covers and a verifier would then reject a bundle this install really signed.
				const res = await fetch(API + "/audit/bundle", { headers: authHeaders() });
				if (res.status === 401) {
					requireLogin();
					return;
				}
				if (res.status === 409) {
					// The chain itself is why there is no bundle. That is a finding, not a failed
					// download, so it is reported where the verdict lives instead of as an error.
					renderBundleRefusal(badge, await res.json());
					return;
				}
				if (!res.ok) {
					let msg = "HTTP " + res.status;
					try {
						const e = await res.json();
						if (e && e.error) msg = e.error;
					} catch (_) { /* a non-JSON error body leaves the status message. */ }
					throw new Error(msg);
				}
				downloadBlob("switchtender-audit.loomseal.json", "application/json", await res.text());
			} catch (err) {
				setStatus("Could not build the bundle: " + err.message);
			} finally {
				bundle.disabled = false;
			}
		});
	}
}

// tdTime builds a table cell showing a relative age with the full timestamp on hover. It carries
// the timestamp so a background timer can keep the age current.
function tdTime(iso, empty) {
	const el = td(iso ? relTime(iso) : (empty || ""));
	if (iso) {
		// The hover carries the exact value, and the cell carries a control that copies it, because
		// a reader who wants a timestamp wants to put it somewhere else.
		el.dataset.tip = exactTime(iso);
		el.dataset.time = iso;
		el.classList.add("reltime");
		el.appendChild(copyButton(new Date(iso).toISOString(), "Copy this timestamp"));
	}
	return el;
}

// refreshRelTimes rewrites every relative-age cell so ages stay current without a reload.
//
// Only the leading age text is rewritten, not the whole cell. Setting textContent replaced every
// child, which removed the copy-timestamp button tdTime appends beside the age, so on the first
// twenty-second tick every timestamp across the fleet, drift, tasks, host, audit, and other tables
// silently lost its copy control. Updating the text node in place leaves the button, and any other
// element child, untouched.
function refreshRelTimes() {
	for (const el of document.querySelectorAll(".reltime[data-time]")) {
		const text = relTime(el.dataset.time);
		const first = el.firstChild;
		if (first && first.nodeType === 3) {
			first.nodeValue = text;
		} else {
			el.insertBefore(document.createTextNode(text), el.firstChild);
		}
	}
}

// wireModalExits gives a dialog the standard three exits, the close button, a backdrop click, and
// Escape, without requiring an open button, for dialogs the page opens programmatically. The
// launch-with-overrides and survey dialogs had only their close control, which on a phone is the
// difference between a dialog and a trap.
function wireModalExits(name) {
	const modal = document.getElementById(name + "-modal");
	if (!modal || modal.dataset.exitsWired) return;
	modal.dataset.exitsWired = "true";
	const close = () => { modal.hidden = true; };
	const closeBtn = document.getElementById(name + "-close");
	if (closeBtn) closeBtn.addEventListener("click", close);
	modal.addEventListener("click", (e) => { if (e.target === modal) close(); });
	document.addEventListener("keydown", (e) => { if (e.key === "Escape" && !modal.hidden) close(); });
}

// dialogOpeners remembers what had focus when each dialog opened, keyed by the dialog's id prefix, so
// closing hands focus back rather than dropping it.
const dialogOpeners = {};

// openDialog shows a dialog that is not a create form, giving it the same treatment wireModal gives
// those: it announces itself as a dialog, takes focus, and hands focus back when it closes.
//
// The launch dialogs are the last thing between a click and a change on real hosts, and they had none of
// it. A keyboard user who pressed Launch was still standing on the page behind, with the dialog's own
// fields reachable only by tabbing through everything else, and a screen reader was told nothing had
// happened at all.
function openDialog(name) {
	const modal = document.getElementById(name + "-modal");
	if (!modal) return;
	const card = modal.querySelector(".modal-card") || modal;
	card.setAttribute("role", "dialog");
	card.setAttribute("aria-modal", "true");
	dialogOpeners[name] = document.activeElement;
	modal.hidden = false;
	const first = modal.querySelector(
		"input:not([type=hidden]):not([disabled]), select:not([disabled]), textarea:not([disabled])") ||
		modal.querySelector("button:not(.modal-close):not([disabled])") ||
		modal.querySelector(".modal-close");
	if (first && first.focus) first.focus();
	if (!modal.dataset.escWired) {
		modal.dataset.escWired = "true";
		document.addEventListener("keydown", (e) => {
			if (e.key === "Escape" && !modal.hidden) closeDialog(name);
		});
	}
}

// closeDialog hides a dialog opened with openDialog and returns focus to whatever opened it.
function closeDialog(name) {
	const modal = document.getElementById(name + "-modal");
	if (modal) modal.hidden = true;
	const opener = dialogOpeners[name];
	if (opener && opener.focus) opener.focus();
	dialogOpeners[name] = null;
}

// wireModal wires a create dialog: the open button shows it; the close button, a backdrop click, and
// Escape hide it. name is the shared id prefix for the open, modal, and close elements.
function wireModal(name) {
	const openBtn = document.getElementById(name + "-open");
	const modal = document.getElementById(name + "-modal");
	if (!openBtn || !modal) return;
	const card = modal.querySelector(".modal-card");
	if (card) {
		card.setAttribute("role", "dialog");
		card.setAttribute("aria-modal", "true");
	}
	let opener = null;
	const close = () => {
		modal.hidden = true;
		if (opener && opener.focus) opener.focus();
	};
	openBtn.addEventListener("click", () => {
		opener = document.activeElement;
		modal.hidden = false;
		const first = modal.querySelector("input, select, textarea") ||
			modal.querySelector("button:not(.modal-close)");
		if (first) first.focus();
	});
	const closeBtn = document.getElementById(name + "-close");
	if (closeBtn) closeBtn.addEventListener("click", close);
	modal.addEventListener("click", (e) => { if (e.target === modal) close(); });
	document.addEventListener("keydown", (e) => { if (e.key === "Escape" && !modal.hidden) close(); });
	modal.addEventListener("keydown", (e) => {
		if (e.key !== "Tab" || modal.hidden) return;
		const focusable = modal.querySelectorAll(
			"a[href], button:not([disabled]), input:not([disabled]), " +
			"select:not([disabled]), textarea:not([disabled])");
		if (focusable.length === 0) return;
		const first = focusable[0];
		const last = focusable[focusable.length - 1];
		if (e.shiftKey && document.activeElement === first) {
			e.preventDefault();
			last.focus();
		} else if (!e.shiftKey && document.activeElement === last) {
			e.preventDefault();
			first.focus();
		}
	});
}

