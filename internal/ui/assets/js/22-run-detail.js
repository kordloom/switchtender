// wireActions hooks up the cancel and retry buttons for the run being viewed.
function wireActions(runId) {
	const cancel = document.getElementById("cancel-run");
	if (cancel) cancel.addEventListener("click", async () => {
		if (!window.confirm("Cancel this run?")) return;
		cancel.disabled = true;
		try {
			await postAction("/runs/" + runId + "/cancel");
		} catch (e) {
			setStatus("Cancel failed: " + e.message);
			cancel.disabled = false;
		}
	});
	const retry = document.getElementById("retry-run");
	if (retry) retry.addEventListener("click", async () => {
		retry.disabled = true;
		try {
			const created = await postAction("/runs/" + runId + "/retry");
			window.location.href = "/ui/runs/" + created.id;
		} catch (e) {
			setStatus("Retry failed: " + e.message);
			retry.disabled = false;
		}
	});
	// Approve and Reject ask for the approver's reason, which the server masks, records as audit
	// evidence, and commits to the chain, and which the rule that held the run may require.
	const decide = (btn, approve) => async () => {
		const requirement = decisionRun ? decisionRun.require_reason : "";
		btn.disabled = true;
		try {
			const done = await decideWithReason("/runs/" + runId + (approve ? "/approve" : "/reject"), {}, {
				title: approve ? "Approve this run" : "Reject this run",
				action: approve ? "Approve" : "Reject",
				required: reasonRequired(requirement, approve),
				requiredBy: decisionRun && decisionRun.held_by_policy
					? "the rule that held it (" + decisionRun.held_by_policy + ")" : "",
			});
			if (done !== null) {
				location.reload();
				return;
			}
		} catch (e) {
			setStatus((approve ? "Approve" : "Reject") + " failed: " + e.message);
		}
		btn.disabled = false;
	};
	const approve = document.getElementById("approve-run");
	if (approve) approve.addEventListener("click", decide(approve, true));
	const reject = document.getElementById("reject-run");
	if (reject) reject.addEventListener("click", decide(reject, false));
	const explainClose = document.getElementById("explain-close");
	if (explainClose) {
		explainClose.addEventListener("click", () => {
			const panel = document.getElementById("explain-panel");
			if (panel) panel.hidden = true;
		});
	}
	const explain = document.getElementById("explain-run");
	if (explain) {
		explain.addEventListener("click", async () => {
			const panel = document.getElementById("explain-panel");
			const bodyEl = document.getElementById("explain-body");
			if (panel) panel.hidden = false;
			// With no AI provider the click answers immediately with the standard off notice
			// instead of a round trip that fails with a line most people miss.
			if (aiOff()) {
				if (bodyEl) {
					bodyEl.textContent = "";
					bodyEl.appendChild(aiOffNoticeEl(
						"Advisory AI is off on this server. Turn it on to get a failure diagnosis grounded in this run."));
				}
				return;
			}
			if (bodyEl) bodyEl.textContent = "Reading the run…";
			explain.disabled = true;
			try {
				const res = await postAction("/runs/" + runId + "/explain");
				if (bodyEl) {
					bodyEl.textContent = res.explanation || "No explanation was returned.";
					const note = hiddenValuesNote(res.hidden_values);
					if (note) bodyEl.appendChild(note);
				}
			} catch (e) {
				if (bodyEl) {
					bodyEl.textContent = e.message === "ai is not enabled"
						? "AI triage is not enabled on this server."
						: "Could not explain the run: " + e.message;
				}
			} finally {
				explain.disabled = false;
			}
		});
	}
}

// hiddenValuesNote says, beside the AI answer, how many values in the command were hidden from the
// model. The model reads the masked command, so its answer cannot weigh what those values do, and
// the reader is told rather than left to assume it saw what the What will run block shows. It
// returns null when nothing was hidden.
function hiddenValuesNote(count) {
	const n = Number(count) || 0;
	if (n <= 0) return null;
	const note = document.createElement("p");
	note.className = "muted explain-hidden";
	note.textContent = (n === 1 ? "1 value" : n + " values") + " in the command " +
		(n === 1 ? "was" : "were") + " hidden from the model, so this answer does not account for " +
		(n === 1 ? "it." : "them.");
	return note;
}

// updateActions shows cancel while the run is active and retry on a finished split that did not
// fully succeed.
function updateActions(run) {
	rememberDecisionRun(run);
	const cancel = document.getElementById("cancel-run");
	const retry = document.getElementById("retry-run");
	if (!cancel || !retry) return;
	const approve = document.getElementById("approve-run");
	const reject = document.getElementById("reject-run");
	const explain = document.getElementById("explain-run");
	const held = run.status === "pending_approval";
	// A workflow that started and now waits at an approval step is decided step by step, in the
	// approval panel on this page. The server refuses a decision on the workflow as a whole, since
	// only a step's own decision may move it, so the run-wide buttons are not drawn for it.
	const pausedWorkflow = held && run.kind === "pipeline" && !!run.started_at;
	if (isReadOnly()) {
		cancel.hidden = true;
		retry.hidden = true;
		if (explain) explain.hidden = true;
		// The decision is what a held run's page exists to show, so Approve and Reject stay, drawn
		// disabled with the reason the way the launch dialog's Launch is, and a note beside them
		// says who decides it, so the page reads as a decision waiting rather than a dead end.
		const decidable = held && !pausedWorkflow;
		for (const btn of [approve, reject]) {
			if (!btn) continue;
			btn.hidden = !decidable;
			btn.disabled = decidable;
			btn.title = readOnlyReason() + ".";
		}
		readOnlyDecisionNote(decidable ? run : null);
		return;
	}
	// A held run is still cancelable, and the API has always allowed it: CancelPending accepts an
	// unclaimed run in pending_approval. Hiding the button left the person who submitted the run with
	// no way to stop it, because rejecting is an admin decision while canceling your own run is
	// operator work. They had to ask an approver to reject something nobody wanted decided.
	// Each control also honors the session's role: the server refuses a viewer's cancel and an
	// operator's approve anyway, and a button whose only future is a 403 reads as breakage.
	cancel.hidden = isTerminal(run.status) || !roleAtLeast("operator");
	// Separation of duties, shown rather than only enforced. When the rule that held this run requires
	// a second person, the requester's Approve button has no future but a refusal, so it is not drawn
	// and the reason is stated. An admin requester keeps Reject, since withdrawing your own request
	// needs nobody else. A requester below admin is refused a reject by the server, so the way out
	// they are told about is the cancel they are drawn.
	const ownRequest = held && run.require_distinct_approver && signedInAs(run.actor);
	if (approve) approve.hidden = !held || pausedWorkflow || !roleAtLeast("admin") || ownRequest;
	if (reject) reject.hidden = !held || pausedWorkflow || !roleAtLeast("admin");
	if (ownRequest) {
		setStatus("You asked for this run, and the rule that held it (" +
			(run.held_by_policy || "an approval rule") + ") requires a different person to approve " +
			"it. You can still " + (roleAtLeast("admin") ? "reject" : "cancel") +
			" it to withdraw the request.");
	}
	const splitParent = (run.kind === "split" || run.shard_count) && !run.parent_id;
	retry.hidden = !(splitParent && isTerminal(run.status) && run.status !== "succeeded") ||
		!roleAtLeast("operator");
	if (explain) {
		const heldProposal = held && (run.proposed_from || run.intent);
		// No role term. The server grants this route to a viewer on purpose, because explaining a
		// run is an advisory read, and the viewer role is the one an outside auditor is given: the
		// session most likely to want to know why a run failed was the one the button was hidden
		// from. What it is gated on is the run having something to explain.
		explain.hidden = !(run.status === "failed" || run.status === "interrupted" || heldProposal);
	}
}

// readOnlyDecisionNote says, beside a held run's disabled Approve and Reject, who decides it and why
// nothing here can. It sits beside the buttons rather than in the status line, which the page
// clears once the run is drawn. It is drawn once and kept current across header refreshes, and
// removed for a run that is not waiting on a decision.
function readOnlyDecisionNote(run) {
	const actions = document.querySelector("main.content .actions");
	if (!actions) return;
	let note = document.getElementById("decide-note");
	if (!run) {
		if (note) note.remove();
		return;
	}
	if (!note) {
		note = document.createElement("span");
		note.id = "decide-note";
		note.className = "ro-note";
		actions.appendChild(note);
	}
	note.textContent = decidersOf(run) + " " + readOnlyReason() + ".";
}

// decidersOf says who decides a held run, in the words the Needs attention panel uses. Rejecting is
// open to any admin. A rule that requires a different approver restricts only the approval, and
// excludes the account that asked, which for an agent is the account the agent acts for.
function decidersOf(run) {
	if (!run.require_distinct_approver) {
		return "An admin decides this run here, with Approve or Reject.";
	}
	const account = run.account || run.actor;
	let asker = account || "the account that asked";
	if (account && run.actor_type === "agent" && run.actor && run.actor !== account) {
		asker = account + ", the account agent " + run.actor + " acts for,";
	}
	return "An admin other than " + asker + " approves this run here, and any admin can reject it.";
}

// riskBadge renders a run's graded blast radius. The server computes the grade from the run's tool,
// command, and how wide it targets; it is advisory, so it reads as information rather than as a
// verdict the approver has to argue with.
function riskBadge(risk) {
	const span = document.createElement("span");
	span.className = "risk risk-" + (risk.level || "low");
	span.textContent = risk.level || "low";
	if (risk.reasons && risk.reasons.length) {
		span.dataset.tip = risk.reasons.join("\n");
	}
	return span;
}

// undoBadge renders whether a run can be taken back. It sits beside the risk badge because the two
// answer different questions and an approver needs both: risk says how bad the outcome is, this says
// whether there is a second chance. A fleet restart is high risk and undoes itself; deleting a
// backup set reads quietly and is permanent.
function undoBadge(undo) {
	const span = document.createElement("span");
	const cls = undo.class || "costly";
	span.className = "risk undo-" + cls;
	span.textContent = cls === "costly" ? "undo costs" : cls;
	if (undo.reasons && undo.reasons.length) {
		span.dataset.tip = undo.reasons.join("\n");
	}
	return span;
}

// AGENT_DEFAULT_HOLD is how the server names the built-in hold on a run an agent asked for, the
// same string as policy.AgentDefaultName.
const AGENT_DEFAULT_HOLD = "requested by an agent, held by default";

// heldLabel says why a held run waits: the rule that held it, quoted as its name, or for the
// built-in agent hold, the reason itself, since it is not a rule anybody wrote or can find in the
// policy list.
function heldLabel(rule) {
	if (!rule) return "Held for approval";
	if (rule === AGENT_DEFAULT_HOLD) return "Held for approval: " + rule;
	return "Held for approval by \"" + rule + "\"";
}

// renderRiskCallout spells out why a held run is graded as it is, in the place the decision is made.
// A tooltip is enough for a run that is only being read, but an approver deciding whether to let a
// change through should not have to hover to find out that it destroys infrastructure. It shows only
// while the run is held, and disappears once the decision is taken.
function renderRiskCallout(run) {
	const host = document.getElementById("risk-callout");
	if (!host) return;
	const risk = run.risk;
	if (!risk || run.status !== "pending_approval") {
		host.hidden = true;
		host.textContent = "";
		return;
	}
	host.textContent = "";
	host.className = "risk-callout risk-" + (risk.level || "low");
	const head = document.createElement("div");
	head.className = "risk-callout-head";
	const label = document.createElement("strong");
	label.textContent = heldLabel(run.held_by_policy);
	head.appendChild(label);
	head.appendChild(riskBadge(risk));
	if (run.reversibility) head.appendChild(undoBadge(run.reversibility));
	host.appendChild(head);
	const covers = branchGapText(run.pinned_commit, run.branch_gap, run.kind === "pipeline");
	if (covers) {
		const commit = document.createElement("p");
		commit.className = "risk-hold-note approval-commit";
		commit.title = run.pinned_commit;
		commit.textContent = covers;
		host.appendChild(commit);
	}
	const lasts = approvalAgeText(run.approval_max_age_hours);
	if (lasts) {
		const age = document.createElement("p");
		age.className = "risk-hold-note";
		age.textContent = lasts;
		host.appendChild(age);
	}
	const why = document.createElement("ul");
	why.className = "risk-reasons";
	// Both gradings' reasons, because the approver is deciding once and the two answer different
	// halves of the same question.
	const reasons = (risk.reasons || []).concat(
		(run.reversibility && run.reversibility.reasons) || []);
	for (const reason of reasons) {
		const li = document.createElement("li");
		li.textContent = reason;
		why.appendChild(li);
	}
	if (why.children.length) host.appendChild(why);
	const scanned = scanNote(run);
	if (scanned) host.appendChild(scanned);
	// A hold note the scan's box does not carry is shown on its own, such as why the built-in hold
	// keeps an agent's dry run or apply waiting, so the approver reads why before deciding.
	if (!scanned && run.hold_note) {
		const note = document.createElement("p");
		note.className = "risk-hold-note";
		note.textContent = run.hold_note;
		host.appendChild(note);
	}
	const facts = factCacheNote(run);
	if (facts) host.appendChild(facts);
	const pins = executionPinsNote(run);
	if (pins) host.appendChild(pins);
	host.hidden = false;
}

// scanNote names what a held run may run for real, or returns null when the gate found it change
// free. A dry run reads as harmless, so an approver shown only the mode would release a change
// believing it was a preview. The gate's scan records what runs for real, worded for the tool: each
// play, block, task, role, or include that sets check_mode to something other than true, or each
// external data source by the address a plan gives it, and anything it could not read. This lists
// them where the decision is made, with the note on why the rule held the run and how to change
// that, and says what the scan read so the approver can see the classification's basis.
function scanNote(run) {
	const scans = Array.isArray(run.dry_run_scans) ? run.dry_run_scans : [];
	const held = scans.find((s) => (s.findings && s.findings.length) || (s.unread && s.unread.length));
	if (!held) return null;
	const box = document.createElement("div");
	box.className = "risk-forced";
	const lead = document.createElement("p");
	lead.textContent = scanLead(held);
	box.appendChild(lead);
	const list = document.createElement("ul");
	list.className = "risk-reasons";
	for (const s of scans) {
		const prefix = s.step ? "step \"" + s.step + "\": " : "";
		const entries = (s.findings || []).concat((s.unread || []).map((u) => "could not read " + u));
		for (const entry of entries) {
			const li = document.createElement("li");
			li.textContent = prefix + entry;
			list.appendChild(li);
		}
	}
	box.appendChild(list);
	if (run.hold_note) {
		const note = document.createElement("p");
		note.className = "risk-hold-note";
		note.textContent = run.hold_note;
		box.appendChild(note);
	}
	const read = document.createElement("p");
	read.className = "risk-scan-read";
	read.textContent = scans.map(scanRead).join(" ");
	box.appendChild(read);
	return box;
}

// SCAN_CLASSES words a scan's classification as the approver reads it.
const SCAN_CLASSES = {
	change_free: "change free",
	not_change_free: "not change free",
	incomplete: "incomplete, since something could not be read",
};

// scanLead opens the note for the scan that held the run, worded for its tool and for whether it
// found something or only could not read everything.
function scanLead(held) {
	const found = held.findings && held.findings.length;
	if (held.tool === "terraform" || held.tool === "opentofu") {
		return found
			? "This plan is not a preview. Planning it runs these programs:"
			: "This plan was not shown to be a preview. The gate could not read all of its configuration:";
	}
	return found
		? "This dry run is not a preview. Its playbook runs this work for real even under check mode:"
		: "This dry run was not shown to be a preview. The gate could not read all of its playbook:";
}

// scanRead says what one scan read and what it concluded, so the classification can be traced. A
// plan's scan also says whether the module download the gate ran before reading it completed.
function scanRead(s) {
	const inputs = Array.isArray(s.inputs) ? s.inputs.length : 0;
	let text = (s.step ? "Step \"" + s.step + "\": read by " : "Read by ") + s.scanner + " version " +
		s.version + ", " + inputs + (inputs === 1 ? " file" : " files");
	if (s.source) text += ", " + s.source;
	if (s.fetch) {
		text += s.fetch.exit_status === 0 && !s.fetch.error
			? ", modules downloaded first by the gate's " + s.fetch.command + " (exit status 0)"
			: ", the gate's " + s.fetch.command + " did not download its modules (exit status " +
				s.fetch.exit_status + ")";
	}
	return text + ": " + (SCAN_CLASSES[s.classification] || s.classification) + ".";
}

// loadPipeline renders a pipeline run as an ordered list of step runs, refreshed live over the
// pipeline's event stream while it is active.
async function loadPipeline(pipelineId) {
	const run = await getJSON("/runs/" + pipelineId);
	const stepData = await getJSON("/runs/" + pipelineId + "/steps");
	renderHeader(run);
	renderSteps(stepData.steps || [], run);
	setStatus("");
	if (!isTerminal(run.status)) {
		await openPipelineStream(pipelineId);
	}
}

// headerTimer coalesces live header refreshes, so a burst of events refreshes the status,
// duration, and action row once every few seconds rather than once per event.
let headerTimer = null;

// scheduleHeaderRefresh re-reads the run and redraws its header while it executes. Without it the
// header rendered once at load and then froze: a run that moved from pending to running to failed
// kept its first badge and its stale action buttons until the end signal, or forever if the end
// was missed.
function scheduleHeaderRefresh(runId) {
	if (headerTimer !== null) return;
	headerTimer = window.setTimeout(async () => {
		headerTimer = null;
		try {
			const run = await getJSON("/runs/" + runId);
			if (!detailState || detailState.runId !== runId) return;
			detailState.run = run;
			renderHeader(run);
		} catch (_) { /* keep the last header on a refresh failure */ }
	}, 3000);
}

// streamIndicator wires a stream's lifecycle into the live indicator. The browser retries a
// dropped stream on its own, so an error normally only flips the label to reconnecting. But a
// stream the browser has given up on, an expired token answered with 401 or a response that is
// not a stream at all, fires its error with the source already closed and never retries: saying
// "reconnecting" forever was a promise nothing was keeping. That state now says the live view is
// gone and offers the reload that actually resumes it.
function streamIndicator(source, onReconnect, onClosed) {
	const indicator = document.getElementById("live-indicator");
	if (!indicator) return;
	indicator.hidden = false;
	let dropped = false;
	source.onopen = () => {
		indicator.textContent = "live";
		// A stream that resumes after a drop missed whatever was sent meanwhile. The caller says
		// how to catch up, since only it knows whether a cursor already covers the gap.
		if (dropped && onReconnect) onReconnect();
		dropped = false;
	};
	source.onerror = () => {
		if (source.readyState === 2) {
			// The browser gave up and will never retry this source. On a secured install that is
			// every drop, because the ticket in the URL was consumed on first open, so the live
			// view used to die on one sleep or idle-recycle. The caller re-mints a fresh ticket
			// and resumes from its cursor; only when it declines, out of retries, is the view
			// honestly lost.
			if (onClosed && onClosed()) {
				dropped = true;
				indicator.textContent = "reconnecting";
				return;
			}
			indicator.textContent = "";
			const link = document.createElement("a");
			link.href = location.href;
			link.textContent = "live view lost, reload to resume";
			indicator.appendChild(link);
			return;
		}
		dropped = true;
		indicator.textContent = "reconnecting";
	};
}

// openPipelineStream refreshes the header and step list as step events arrive, coalescing bursts
// into one refresh, and settles on the final state at the end signal.
async function openPipelineStream(pipelineId) {
	if (streamState.runId !== pipelineId) streamState = { runId: pipelineId, retries: 0, ended: false };
	const source = new EventSource(await streamURL("/runs/" + pipelineId + "/stream", pipelineId));
	// The same re-mint loop the single-run stream has, for the same reason: a single-use ticket
	// means the browser's own retry always gets 401, so without this one laptop sleep killed the
	// pipeline view for good. The stream carries no cursor, so the reopen's refresh covers the gap.
	streamIndicator(source, null, () => {
		if (streamState.ended || streamState.retries >= 6) return false;
		streamState.retries++;
		source.close();
		setTimeout(() => {
			openPipelineStream(pipelineId).catch(() => {});
		}, Math.min(15000, 1000 * Math.pow(2, streamState.retries - 1)));
		return true;
	});
	source.addEventListener("open", () => { streamState.retries = 0; });
	let pending = null;
	const refresh = async () => {
		pending = null;
		try {
			const run = await getJSON("/runs/" + pipelineId);
			const stepData = await getJSON("/runs/" + pipelineId + "/steps");
			renderHeader(run);
			renderSteps(stepData.steps || [], run);
		} catch (_) { /* keep the last view on a refresh failure */ }
	};
	source.addEventListener("event", () => {
		if (!pending) {
			pending = setTimeout(refresh, 250);
		}
	});
	source.addEventListener("end", () => {
		source.close();
		refresh();
	});
}

// renderSteps lists a pipeline's step runs in order with status and playbook, each with the What will
// run block for what it executes. A step the workflow has not reached has no step run yet, so it is
// drawn from the workflow's own steps in run, which is how a held workflow that has not started
// shows every step's command before anyone approves it.
function renderSteps(steps, run) {
	const panel = document.getElementById("steps-panel");
	const list = document.getElementById("steps");
	list.innerHTML = "";
	const reached = new Set(steps.map((s) => s.step_name));
	const declared = (run && run.steps) || [];
	const planned = declared.filter((p) => !reached.has(p.name));
	if (!steps.length && !planned.length) {
		panel.hidden = true;
		return;
	}
	for (const s of steps) {
		const idx = (s.step_index !== undefined && s.step_index !== null) ? Number(s.step_index) + 1 : "?";
		const row = document.createElement("a");
		row.className = "shard-row";
		row.href = "/ui/runs/" + s.id;
		row.appendChild(badge(s.status));
		const label = document.createElement("span");
		label.className = "shard-label";
		let text = idx + ". " + (s.step_name || "step");
		// An approval step ran nothing, so it is named for what it is rather than given a playbook
		// label it does not have.
		const detail = s.kind === "approval" ? approvalStepLabel(s) : toolLabel(s);
		if (detail) {
			text += "  ·  " + detail;
		}
		if (s.attempt) {
			text += "  ·  retry " + s.attempt;
		}
		label.textContent = text;
		row.appendChild(label);
		list.appendChild(stepEntry(row, whatWillRunEl(s)));
	}
	for (const p of planned) {
		const row = document.createElement("div");
		row.className = "shard-row";
		const label = document.createElement("span");
		label.className = "shard-label";
		const detail = p.type === "approval" ? "approval" : toolLabel(p);
		label.textContent = (declared.indexOf(p) + 1) + ". " + (p.name || "step") +
			(detail ? "  ·  " + detail : "") + "  ·  not started";
		row.appendChild(label);
		list.appendChild(stepEntry(row, whatWillRunEl(p)));
	}
	panel.hidden = false;
}

// stepEntry wraps one step's row and its What will run block, when it has one, in a single entry.
function stepEntry(row, block) {
	const entry = document.createElement("div");
	entry.className = "step-entry";
	entry.appendChild(row);
	if (block) entry.appendChild(block);
	return entry;
}

// approvalStepLabel says where a workflow approval step stands: waiting, approved, denied, timed out,
// or withdrawn with the workflow.
function approvalStepLabel(s) {
	switch (s.status) {
	case "pending_approval": return "approval, waiting for a decision";
	case "succeeded": return "approval, approved";
	case "rejected": return "approval, denied";
	case "failed": return "approval, " + (s.error && s.error.startsWith("timed out") ? "timed out" : "failed");
	case "canceled": return "approval, withdrawn";
	}
	return "approval";
}

// loadSingle renders a normal run and streams it live while it is active.
async function loadSingle(run) {
	const events = await loadAllEvents(run.id);
	detailState = { runId: run.id, run, events };
	detailState.lastSeq = lastSeq(detailState.events);
	renderDetail();
	setStatus("");
	if (!isTerminal(run.status)) {
		// What the run printed before the page arrived is read from storage, and the stream picks
		// up exactly where that read ended. Opened with no log cursor, the stream began at the log's
		// current end, so the first lines were lost, and a run that finished before the stream
		// connected showed no output at all.
		const logSeq = await loadStoredLog(run.id, true);
		await openStream(run.id, detailState.lastSeq, logSeq);
		return;
	}
	await loadStoredLog(run.id);
}

// loadParent renders a split run by merging every shard's events into one matrix. While the parent
// is active the merged grid fills in live from the parent's event stream, which carries every
// shard's events.
async function loadParent(parentId) {
	const run = await getJSON("/runs/" + parentId);
	const shardData = await getJSON("/runs/" + parentId + "/shards");
	const shards = shardData.shards || [];

	detailState = { runId: parentId, run, events: await mergedShardEvents(shards) };
	renderDetail();
	renderShards(shards);
	setStatus("");

	if (!isTerminal(run.status)) {
		await openParentStream(parentId);
		return;
	}
	// A parent's own log carries the shard fan-out rather than a play's output, and each shard has
	// its own page, so this is the tail of what the parent itself did.
	await loadStoredLog(parentId);
}

// mergedShardEvents reads every shard's event history and merges it into one list for the matrix.
// A shard whose events cannot be read contributes nothing rather than failing the whole view.
async function mergedShardEvents(shards) {
	const perShard = await Promise.all(shards.map((s) => loadAllEvents(s.id).catch(() => [])));
	return [].concat.apply([], perShard);
}

// reconcileParent redraws the merged matrix from a fresh read of every shard, discarding the folded
// model so the new events are folded from scratch. Anything the live view missed is recovered here.
async function reconcileParent(parentId) {
	const shardData = await getJSON("/runs/" + parentId + "/shards");
	const shards = shardData.shards || [];
	const events = await mergedShardEvents(shards);
	if (!detailState || detailState.runId !== parentId) return;
	detailState.events = events;
	detailState.model = null;
	renderDetail();
	renderShards(shards);
}

// openParentStream applies shard events to the merged matrix as they arrive. A stats event means a
// shard finished, so the shard list refreshes, and the end signal settles the final state.
//
// The stream opens without a resume cursor, unlike a single run's. A shard's events are stored under
// the shard, and each shard's history was read through its own endpoint, so the highest sequence
// seen during those reads is a cursor in a shard's space and means nothing to the parent's. There is
// no parent-space cursor to derive from what the page has, so instead the end signal re-reads every
// shard and refolds the matrix. That closes the window between the per-shard reads and the stream
// connecting: whatever the live view missed is on the page by the time the run is finished.
async function openParentStream(parentId) {
	if (streamState.runId !== parentId) streamState = { runId: parentId, retries: 0, ended: false };
	const source = new EventSource(await streamURL("/runs/" + parentId + "/stream", parentId));
	// The parent stream has no resume cursor, so a reconnect re-reads every shard whole. The
	// re-mint loop exists here for the same reason as everywhere else: single-use tickets make
	// the browser's own retry a guaranteed 401, and a matrix that dies on one dropped connection
	// is a live view in name only.
	streamIndicator(source, () => { reconcileParent(parentId).catch(() => {}); }, () => {
		if (streamState.ended || streamState.retries >= 6) return false;
		streamState.retries++;
		source.close();
		setTimeout(() => {
			openParentStream(parentId).then(() => reconcileParent(parentId)).catch(() => {});
		}, Math.min(15000, 1000 * Math.pow(2, streamState.retries - 1)));
		return true;
	});
	source.addEventListener("open", () => { streamState.retries = 0; });
	const refreshShards = async () => {
		try {
			const shardData = await getJSON("/runs/" + parentId + "/shards");
			renderShards(shardData.shards || []);
		} catch (_) { /* keep the last shard list on a refresh failure */ }
	};
	source.addEventListener("event", (e) => {
		try {
			const ev = JSON.parse(e.data);
			applyLiveEvent(ev);
			scheduleHeaderRefresh(parentId);
			if (ev.type === "stats") {
				refreshShards();
			}
		} catch (_) { /* ignore a malformed event */ }
	});
	source.addEventListener("end", async () => {
		streamState.ended = true;
		source.close();
		try {
			detailState.run = await getJSON("/runs/" + parentId);
			renderDetail();
		} catch (_) { /* keep the last header on refresh failure */ }
		try {
			await reconcileParent(parentId);
		} catch (_) {
			// A failed reconcile leaves the live view as it stands, which is still the shard list.
			refreshShards();
		}
	});
}

// renderShards lists the shard runs of a split with status and host count.
function renderShards(shards) {
	const panel = document.getElementById("shards-panel");
	const list = document.getElementById("shards");
	list.innerHTML = "";
	if (!shards.length) {
		panel.hidden = true;
		return;
	}
	for (const s of shards) {
		const hostCount = s.limit ? s.limit.split(",").length : 0;
		const idx = (s.shard_index !== undefined && s.shard_index !== null) ? s.shard_index : "?";
		const row = document.createElement("a");
		row.className = "shard-row";
		row.href = "/ui/runs/" + s.id;
		row.appendChild(badge(s.status));
		const label = document.createElement("span");
		label.className = "shard-label";
		label.textContent = "Shard " + idx + "  ·  " + hostCount + " host" + (hostCount === 1 ? "" : "s");
		row.appendChild(label);
		list.appendChild(row);
	}
	panel.hidden = false;
}

// isTerminal reports whether a run status is final.
function isTerminal(status) {
	return status === "succeeded" || status === "failed" ||
		status === "canceled" || status === "interrupted" || status === "rejected";
}

// renderDetail redraws the header, matrix, and timeline from the current state. The model is folded
// from the loaded events once and is authoritative from then on, so the raw array is released rather
// than kept alongside a structure that already holds everything read from it. Live events are applied
// to the model in place, which is what keeps a long run from growing the tab without bound.
function renderDetail() {
	renderHeader(detailState.run);
	if (!detailState.model) {
		detailState.model = buildModel(detailState.events || []);
		detailState.events = null;
	}
	renderMatrix(detailState.model);
	renderTimeline(detailState.model);
}

// wireLogDownload saves the whole run log as a file.
//
// The pane shows the tail and can be filtered, and "View full log" opens the whole thing in a tab,
// which a browser may block and which is not a file anybody can attach to a ticket. Every table on
// every page can leave as CSV or JSON; the output of a run is the one body of data on this page
// that could only be read on screen. It fetches the whole log rather than the shown tail, since a
// file is wanted for what is not on screen.
function wireLogDownload(runId) {
	const btn = document.getElementById("log-download");
	if (!btn) return;
	btn.dataset.tip = "Click to save this run's full output as a file";
	btn.addEventListener("click", async () => {
		try {
			const res = await fetchAuthed("/runs/" + runId + "/logs");
			if (!res.ok) throw new Error("HTTP " + res.status);
			downloadBlob("switchtender-" + runId + ".log", "text/plain", await res.text());
		} catch (err) {
			setStatus("Could not download the log: " + err.message);
		}
	});
}

// loadStoredLog fills the log pane for a run that has already finished.
//
// The pane, its filter, and its cap were only ever fed by the live stream, so a run still going
// showed its output and a run that had ended showed nothing. For an Ansible play that was survivable
// because the host matrix and the timeline say what happened. For a script there is no matrix and no
// timeline, because a script has no hosts and no tasks, so the page was a header, a row of buttons,
// and empty space where the only thing the run produced should be. The output was always one click
// away under "View full log", which is one click too many for the thing you came to see.
//
// It reads the tail rather than the whole log. The pane caps itself at logCap anyway, and a finished
// run's log can be far larger than that.
//
// It returns the store sequence the read ended at, which a live run's stream resumes from, or zero
// when there was nothing to read or the server did not say.
async function loadStoredLog(runId, live) {
	let seq = 0;
	try {
		// Ask for the tail rather than the whole log. The pane caps itself at logCap anyway, and it
		// used to get there by pulling the entire log into the browser and slicing it: a 213 MB log
		// crossed the network and went through the tab to display a quarter of a megabyte of it.
		const res = await fetchAuthed("/runs/" + runId + "/logs?tail=" + logCap);
		if (!res.ok) return seq;
		const header = res.headers && res.headers.get ? res.headers.get("Switchtender-Log-Seq") : null;
		const parsed = parseInt(header || "0", 10);
		if (Number.isFinite(parsed) && parsed > 0) seq = parsed;
		const text = await res.text();
		if (!text.trim()) return seq;
		detailState.logRaw = text.slice(-logCap);
		// Say so when this is a tail, or the reader takes the first line on screen for the first
		// line of the run.
		const omitted = parseInt(res.headers && res.headers.get
			? res.headers.get("Switchtender-Log-Omitted-Bytes") || "0" : "0", 10);
		detailState.logOmitted = Number.isFinite(omitted) ? omitted : 0;
		renderLogView();
		const head = document.querySelector("#log-panel h2");
		if (head) {
			const label = live ? "Live output" : "Output";
			head.textContent = detailState.logOmitted > 0
				? label + ", last " + fmtBytes(detailState.logRaw.length) + " of " +
					fmtBytes(detailState.logOmitted + detailState.logRaw.length)
				: label;
		}
		document.getElementById("log-panel").hidden = false;
		// The pane opens at the end, where a failure is and where a live run's next line lands.
		const pre = document.getElementById("log");
		pre.scrollTop = pre.scrollHeight;
	} catch {
		// A log that cannot be read leaves the pane hidden rather than showing an empty box: the
		// full log button is still there and says the same thing more honestly.
	}
	return seq;
}

// GRID_COALESCE_MS is how long a burst of structural events is allowed to gather before the grid is
// redrawn. Adding a host or a task changes the shape of the matrix, so it cannot be patched in place
// the way a single cell can; redrawing per event costs hosts times tasks each time, and a run that
// discovers a hundred hosts in a second would spend the burst rebuilding the same grid. One frame's
// worth of delay is imperceptible and collapses the burst into a single redraw.
const GRID_COALESCE_MS = 120;

// gridTimer holds the pending coalesced redraw, or null when none is scheduled.
let gridTimer = null;

// scheduleGrid redraws the matrix and the timeline once the current burst of structural changes
// settles. Repeated calls inside the window collapse into one redraw of the model's latest state.
function scheduleGrid() {
	if (gridTimer !== null) return;
	gridTimer = window.setTimeout(() => {
		gridTimer = null;
		if (!detailState || !detailState.model) return;
		renderMatrix(detailState.model);
		renderTimeline(detailState.model);
	}, GRID_COALESCE_MS);
}

// runStreamPath builds a run's live stream path carrying the resume cursor. The cursor is always
// sent, zero included: the server treats the parameter's presence as authoritative and a stream
// opened without it starts at the current end of the event log. Dropping a zero cursor therefore
// lost every event stored between the history fetch and the stream connecting, which on a run that
// starts fast is its first tasks. Sending zero replays from the start instead, and the caller's
// sequence guard discards whatever it already has.
function runStreamPath(runId, afterSeq, logAfterSeq) {
	let path = "/runs/" + runId + "/stream?after=" + (afterSeq || 0);
	// The log cursor rides along only on a re-mint. A fresh EventSource never sends
	// Last-Event-ID, so on a secured install every reconnect used to start the log at its
	// current end: the lines written during the outage vanished from the live view, and the
	// operator watching a destructive run had a hole exactly where the interesting part
	// happened.
	if (logAfterSeq != null) path += "&logafter=" + logAfterSeq;
	return path;
}

// streamCursorOf reads the composite "eventSeq:logSeq" id the server stamps on every frame, so a
// re-mint can resume both cursors the way an automatic reconnect would have.
function streamCursorOf(id) {
	const parts = String(id || "").split(":");
	if (parts.length !== 2) return null;
	const ev = Number(parts[0]);
	const lg = Number(parts[1]);
	if (!Number.isFinite(ev) || !Number.isFinite(lg)) return null;
	return { event: ev, log: lg };
}

// openStream subscribes to the run's live output and applies events, logs, and the end signal.
// It resumes after afterSeq so history is never re-sent, and skips any event at or before the
// cursor in case a reconnect replays one.
//
// Reconnection is owned here rather than left to EventSource. A stream ticket is single-use by
// design, so the browser's automatic reconnect replayed a consumed ticket and got 401: one laptop
// sleep, background tab, or load-balancer idle-recycle permanently killed the live view on every
// secured install, and the resume cursor built for exactly that moment never fired. On an error
// the source is closed and reopened with a fresh ticket and the last applied sequence, with a
// small backoff, so the view survives the network instead of dying on it.
// streamState tracks the recovery loop for the run stream now open: how many re-mints in a row
// have been spent and whether the run already ended, reset when a different run's stream opens.
let streamState = { runId: "", retries: 0, ended: false };

async function openStream(runId, afterSeq, logAfterSeq) {
	if (streamState.runId !== runId) streamState = { runId: runId, retries: 0, ended: false };
	const source = new EventSource(
		await streamURL(runStreamPath(runId, afterSeq, logAfterSeq), runId));
	streamIndicator(source, null, () => {
		if (streamState.ended || streamState.retries >= 6) return false;
		streamState.retries++;
		source.close();
		const cursor = (detailState && detailState.lastSeq) || afterSeq || 0;
		const logCursor = detailState && detailState.lastLogSeq != null
			? detailState.lastLogSeq : logAfterSeq;
		setTimeout(() => { openStream(runId, cursor, logCursor); },
			Math.min(15000, 1000 * Math.pow(2, streamState.retries - 1)));
		return true;
	});
	source.addEventListener("open", () => { streamState.retries = 0; });
	source.addEventListener("event", (e) => {
		const cur = streamCursorOf(e.lastEventId);
		if (cur) detailState.lastLogSeq = cur.log;
		try {
			const ev = JSON.parse(e.data);
			if (ev.seq && ev.seq <= (detailState.lastSeq || 0)) return;
			if (ev.seq) detailState.lastSeq = ev.seq;
			applyLiveEvent(ev);
			scheduleHeaderRefresh(runId);
		} catch (_) { /* ignore a malformed event */ }
	});
	source.addEventListener("log", (e) => {
		const cur = streamCursorOf(e.lastEventId);
		if (cur) detailState.lastLogSeq = cur.log;
		try { appendLog(JSON.parse(e.data)); } catch (_) { /* ignore a malformed chunk */ }
		// Tools without structured events stream only log chunks, so the header froze at pending
		// while the log scrolled. The refresh coalesces, so this is cheap.
		scheduleHeaderRefresh(runId);
	});
	source.addEventListener("end", async () => {
		source.close();
		streamState.ended = true;
		const indicator = document.getElementById("live-indicator");
		if (indicator) indicator.hidden = true;
		try {
			detailState.run = await getJSON("/runs/" + runId);
			renderHeader(detailState.run);
			offerRerun(detailState.run);
		} catch (_) { /* keep the last header on refresh failure */ }
		// The ended run's stored log is the record, so a pane the stream left empty is filled from
		// it rather than left blank under a run that printed something.
		if (!(detailState.logRaw || "").trim()) await loadStoredLog(runId);
	});
}

// logCap bounds how many characters the live log pane keeps, so a long run cannot grow it
// without bound. The tail is what matters live; the full log is available on the run itself.
const logCap = 262144;

// appendLog adds a chunk to the live log pane, following the tail only when the view was already
// near the bottom, so a reader scrolled up is not yanked back down. It appends a text node
// rather than rebuilding the whole string, which keeps a long stream from getting quadratic, and
// trims the pane back to the cap when it grows past it.
function appendLog(chunk) {
	const pre = document.getElementById("log");
	detailState.logRaw = ((detailState.logRaw || "") + chunk).slice(-logCap * 2);
	if (detailState.logFilter) {
		renderLogView();
		document.getElementById("log-panel").hidden = false;
		return;
	}
	const nearBottom = pre.scrollHeight - pre.scrollTop - pre.clientHeight < 40;
	pre.appendChild(document.createTextNode(chunk));
	detailState.logLen = (detailState.logLen || 0) + chunk.length;
	if (detailState.logLen > logCap * 2) {
		pre.textContent = pre.textContent.slice(-logCap);
		detailState.logLen = pre.textContent.length;
	}
	document.getElementById("log-panel").hidden = false;
	if (nearBottom) pre.scrollTop = pre.scrollHeight;
}

// renderLogView draws the log pane from the raw buffer, filtered when a query is set.
function renderLogView() {
	const pre = document.getElementById("log");
	const q = (detailState.logFilter || "").toLowerCase();
	if (!q) {
		pre.textContent = detailState.logRaw || "";
		detailState.logLen = pre.textContent.length;
		pre.scrollTop = pre.scrollHeight;
		return;
	}
	const lines = (detailState.logRaw || "").split("\n").filter((l) => l.toLowerCase().includes(q));
	pre.textContent = lines.length ? lines.join("\n") : "No log lines match.";
}

// wireLogFilter filters the live log pane by substring as you type.
function wireLogFilter() {
	const input = document.getElementById("log-filter");
	if (!input) return;
	input.addEventListener("input", () => {
		if (!detailState) return;
		if (detailState.logRaw === undefined) {
			detailState.logRaw = document.getElementById("log").textContent;
		}
		detailState.logFilter = input.value.trim();
		renderLogView();
	});
}

// renderWarningCallout shows a degradation the run survived, such as event capture being
// unavailable. A run that finished green with an empty matrix looks like one that did nothing, so
// the reason belongs on the page rather than only in the server log.
function renderWarningCallout(run) {
	const host = document.getElementById("run-warning");
	if (!host) return;
	if (!run.warning) {
		host.hidden = true;
		host.textContent = "";
		return;
	}
	host.textContent = "";
	const head = document.createElement("div");
	head.className = "risk-callout-head";
	const label = document.createElement("strong");
	label.textContent = "Warning";
	head.appendChild(label);
	host.appendChild(head);
	const why = document.createElement("div");
	why.className = "muted";
	why.textContent = run.warning;
	host.appendChild(why);
	host.hidden = false;
}

// renderPolicyNotes lists the warnings a policy recorded on the run instead of holding it. A policy
// set to note its warnings lets the run go ahead, so this page is where a person reading the run
// learns what it was warned about. It shows whatever the run's status, held by another rule or not,
// because the note is part of the record either way.
function renderPolicyNotes(run) {
	const host = document.getElementById("run-policy-notes");
	if (!host) return;
	host.textContent = "";
	const all = Array.isArray(run.policy_notes) ? run.policy_notes : [];
	const agent = all.filter(isAgentHoldNote);
	const notes = all.filter((n) => !isAgentHoldNote(n));
	if (!all.length) {
		host.hidden = true;
		return;
	}
	host.hidden = false;
	if (agent.length) {
		const agentHead = document.createElement("div");
		agentHead.className = "risk-callout-head";
		const agentLabel = document.createElement("strong");
		agentLabel.textContent = "Agent hold";
		agentHead.appendChild(agentLabel);
		host.appendChild(agentHead);
		const agentLead = document.createElement("div");
		agentLead.className = "muted";
		agentLead.textContent = "An agent asked for this run, so it waits for a person unless an " +
			"exemption covers it. This is part of the run's evidence.";
		host.appendChild(agentLead);
		const agentList = document.createElement("ul");
		agentList.className = "risk-reasons";
		for (const note of agent) {
			const li = document.createElement("li");
			li.textContent = note;
			agentList.appendChild(li);
		}
		host.appendChild(agentList);
	}
	if (!notes.length) return;
	const head = document.createElement("div");
	head.className = "risk-callout-head";
	const label = document.createElement("strong");
	label.textContent = notes.length === 1 ? "Policy note" : "Policy notes";
	head.appendChild(label);
	host.appendChild(head);
	const lead = document.createElement("div");
	lead.className = "muted";
	lead.textContent = "A policy recorded this warning without holding the run. It is part of " +
		"the run's evidence.";
	if (notes.length > 1) {
		lead.textContent = "Policies recorded these warnings without holding the run. They are " +
			"part of the run's evidence.";
	}
	host.appendChild(lead);
	const list = document.createElement("ul");
	list.className = "risk-reasons";
	for (const note of notes) {
		const li = document.createElement("li");
		li.textContent = note;
		list.appendChild(li);
	}
	host.appendChild(list);
	host.hidden = false;
}

// renderFailureCallout says why a run failed, when the server is holding the only copy of the
// reason.
//
// A run that never launched produces no events and a zero-byte log: the tool was missing from PATH,
// an image could not be pulled, a temp file could not be written. The server records that sentence
// on the run itself, and the page rendered every other field of the run and not this one, so a
// stranger who submitted a terraform run without terraform installed saw STATUS failed, a blank
// expanse, and ten buttons, with "View full log" opening nothing. The reason was already in the
// response the page had fetched.
function renderFailureCallout(run) {
	const host = document.getElementById("run-failure");
	if (!host) return;
	host.textContent = "";
	if (!run.error) {
		host.hidden = true;
		return;
	}
	// run.error carries two different situations and they must not be described the same way. A
	// launch failure means nothing ran, so the empty timeline and empty log need explaining. An
	// interrupted, abandoned or orphaned run DID execute and does have output, and telling that
	// reader "this run did not start" and "there is no log" contradicts the log sitting below it.
	// The record already answers this, so no guessing from the error text: a run that was claimed or
	// has a start time executed, whatever went wrong afterward.
	const started = !!(run.started_at || run.claimed_by);
	const head = document.createElement("div");
	head.className = "risk-callout-head";
	const label = document.createElement("strong");
	label.textContent = started ? "This run did not finish" : "This run did not start";
	head.appendChild(label);
	host.appendChild(head);
	const why = document.createElement("pre");
	why.className = "drill-pre";
	why.textContent = run.error;
	host.appendChild(why);
	if (!started) {
		const note = document.createElement("div");
		note.className = "muted";
		note.textContent = "Nothing executed, so there is no log or event stream for this run.";
		host.appendChild(note);
	}
	host.hidden = false;
}

// REPORT_PHASES names what a pull request review plan's pull request was last told.
const REPORT_PHASES = {
	running: "plan running", held: "waiting for approval", succeeded: "plan succeeded",
	failed: "plan failed", canceled: "plan canceled",
};

// reportField renders the pull request a review plan reports to and what it was last told, or
// null for any other run.
function reportField(run) {
	const report = run.pull_request_report;
	if (!report) return null;
	const told = report.phase ? "last told: " + (REPORT_PHASES[report.phase] || report.phase)
		: "nothing reported yet";
	const f = field("Pull request", "#" + report.pull_request + " \u00b7 " + told);
	if (report.reported_at) {
		f.querySelector(".value").dataset.tip = "Reported " + exactTime(report.reported_at);
	}
	return f;
}

// renderReportCallout says when reporting a pull request review plan to its pull request is
// failing. The server retries a forge that refuses or cannot be reached, and the pull request keeps
// showing the last report that landed meanwhile, so without this the run looked fine while its
// pull request showed a stale result.
function renderReportCallout(run) {
	const host = document.getElementById("run-report");
	if (!host) return;
	host.textContent = "";
	const report = run.pull_request_report;
	if (!report || !report.last_error) {
		host.hidden = true;
		return;
	}
	const head = document.createElement("div");
	head.className = "risk-callout-head";
	const label = document.createElement("strong");
	label.textContent = "Reporting to pull request #" + report.pull_request +
		(report.done ? " stopped" : " is failing");
	head.appendChild(label);
	host.appendChild(head);
	const why = document.createElement("pre");
	why.className = "drill-pre";
	why.textContent = report.last_error;
	host.appendChild(why);
	const note = document.createElement("div");
	note.className = "muted";
	if (report.done) {
		note.textContent = "No more attempts will be made. The pull request shows the last " +
			"report that landed.";
	} else {
		const attempts = report.attempts || 0;
		note.textContent = attempts + (attempts === 1 ? " attempt has" : " attempts have") +
			" failed. The next is " + (report.retry_at ? relTime(report.retry_at) : "soon") +
			", and the pull request shows the last report that landed until one does.";
	}
	host.appendChild(note);
	host.hidden = false;
}

// renderWhatWillRun fills the What will run panel above the decision buttons. The header's Command
// field is a summary, the most telling line of the script, so a script that opened with a harmless
// comment read as that comment where the decision was made. This panel holds the whole command and
// every setting that changes what it does, while the run waits for a decision and after it ends. A
// workflow has no command of its own, so its steps carry the block in the step list instead.
function renderWhatWillRun(run) {
	const host = document.getElementById("what-will-run");
	if (!host) return;
	host.textContent = "";
	const block = (run.kind === "pipeline" || (run.steps && run.steps.length)) ? null : whatWillRunEl(run);
	host.hidden = !block;
	if (!block) return;
	const head = document.createElement("div");
	head.className = "panel-head";
	const title = document.createElement("h2");
	title.textContent = !isTerminal(run.status)
		? "What will run"
		: run.started_at ? "What ran" : "What was asked to run";
	head.appendChild(title);
	host.appendChild(head);
	host.appendChild(block);
}

// whatWillRunEl builds the What will run block for a run or one workflow step: the whole command in
// a pre, written as text and never through the short label the runs list uses, with a copy control,
// then one line for each setting that changes what runs. Every value is the run as the server
// returned it, which already masks secret-shaped values for a reader below admin. It returns null
// for an approval step and for a run with nothing to show.
function whatWillRunEl(spec) {
	if (spec.kind === "approval" || spec.type === "approval") return null;
	const tool = spec.tool || "ansible";
	const ansible = tool === "ansible";
	const text = ansible ? (spec.playbook || "") : (spec.command || "");
	if (!text) return null;
	const caption = ansible ? "Playbook"
		: (tool === "terraform" || tool === "opentofu") ? "Directory" : "Command";
	const block = document.createElement("div");
	block.className = "what-will-run";
	const head = document.createElement("div");
	head.className = "what-will-run-head";
	const label = document.createElement("span");
	label.className = "what-will-run-caption";
	label.textContent = caption;
	head.appendChild(label);
	head.appendChild(copyButton(text, "Copy the " + caption.toLowerCase()));
	block.appendChild(head);
	const pre = document.createElement("pre");
	pre.className = "what-will-run-command";
	pre.textContent = text;
	block.appendChild(pre);

	const vars = spec.extra_vars || {};
	const keys = Object.keys(vars).sort();
	if (keys.length) {
		whatWillRunLine(block, "Extra variables", keys.map((k) => k + "=" + varText(vars[k])).join("  "));
	}
	if (spec.sealed_vars && spec.sealed_vars.length) {
		whatWillRunLine(block, "Sealed variables", spec.sealed_vars.join(", ") + " (values sealed)");
	}
	if (spec.tags && spec.tags.length) whatWillRunLine(block, "Tags", spec.tags.join(", "));
	if (spec.skip_tags && spec.skip_tags.length) whatWillRunLine(block, "Skip tags", spec.skip_tags.join(", "));
	if (spec.credential_ids && spec.credential_ids.length) {
		const value = whatWillRunLine(block, "Credentials", "");
		const named = [];
		for (const [i, id] of spec.credential_ids.entries()) {
			if (i) value.appendChild(document.createTextNode(", "));
			const cred = document.createElement("span");
			cred.dataset.credentialId = id;
			cred.dataset.tip = "Credential " + id + ". Its secret is never shown";
			cred.textContent = id;
			value.appendChild(cred);
			named.push(cred);
		}
		credentialNameMap().then((names) => {
			for (const cred of named) {
				const name = names[cred.dataset.credentialId];
				if (name) cred.textContent = name;
			}
		});
	}
	if (spec.git_ref) whatWillRunLine(block, "Git ref", spec.git_ref);
	if (spec.pinned_commit) whatWillRunLine(block, "Pinned commit", spec.pinned_commit);
	if (spec.limit) whatWillRunLine(block, "Limit", spec.limit);
	if (spec.timeout) {
		whatWillRunLine(block, "Timeout", spec.timeout + (spec.timeout === 1 ? " second" : " seconds"));
	}
	return block;
}

// whatWillRunLine appends one labeled setting to a What will run block and returns its value span.
function whatWillRunLine(block, label, text) {
	const line = document.createElement("div");
	line.className = "what-will-run-line";
	const l = document.createElement("span");
	l.className = "what-will-run-label";
	l.textContent = label;
	line.appendChild(l);
	const v = document.createElement("span");
	v.className = "what-will-run-value";
	v.textContent = text;
	line.appendChild(v);
	block.appendChild(line);
	return v;
}

// varText renders one extra variable's value as it reaches the run: a string as it is, anything
// else as JSON.
function varText(value) {
	return typeof value === "string" ? value : JSON.stringify(value);
}

// credentialNamesRead holds the one read of the credential list a page makes for the What will run
// block, so a live refresh of the header does not ask again.
let credentialNamesRead = null;

// credentialNameMap resolves to the stored credentials' names by id. The list carries names and
// kinds and never a secret. A reader it refuses gets an empty map, and the block keeps the ids.
function credentialNameMap() {
	if (!credentialNamesRead) {
		credentialNamesRead = getJSON("/credentials").then((data) => {
			const names = {};
			for (const c of data.credentials || []) names[c.id] = c.name;
			return names;
		}).catch(() => ({}));
	}
	return credentialNamesRead;
}

// inventoryNames caches stored-inventory names by id for the header, filled once per page.
let inventoryNames = null;

// resolveInventoryName fills the header's inventory link with the stored inventory's name once the
// list answers, leaving the unfiltered link in place when it cannot.
async function resolveInventoryName(id, link) {
	if (inventoryNames === null) {
		inventoryNames = {};
		try {
			const data = await getJSON("/inventories");
			for (const i of data.inventories || []) inventoryNames[i.id] = i.name;
		} catch { /* the unfiltered link still works */ }
	}
	const name = inventoryNames[id];
	if (name && link.isConnected) {
		link.textContent = name;
		link.href = "/ui/inventories?q=" + encodeURIComponent(name);
		link.dataset.tip = "Open " + name;
	}
}

// renderHeader fills the run header fields.
function renderHeader(run) {
	const el = document.getElementById("run-header");
	el.innerHTML = "";
	// The proof strip. A run whose request is committed to the chain is the product's whole story,
	// and it used to be invisible here: the spec digest was one of ten identical fields and the
	// evidence exports two of nine identical buttons. One line above the header now says it.
	const oldStrip = document.getElementById("chain-callout");
	if (oldStrip) oldStrip.remove();
	if (run.audit_receipt) {
		const strip = document.createElement("a");
		strip.id = "chain-callout";
		strip.className = "chain-callout";
		strip.href = "/ui/audit";
		strip.innerHTML = '<svg viewBox="0 0 24 24" width="14" height="14" fill="none" ' +
			'stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" ' +
			'aria-hidden="true"><path d="M12 2l8 4v6c0 5-3.5 8.5-8 10-4.5-1.5-8-5-8-10V6z"/>' +
			'<polyline points="8.5 12 11 14.5 15.5 9.5"/></svg>';
		const text = document.createElement("span");
		const seq = String(run.audit_receipt).split(":")[0];
		text.textContent = "On the tamper-evident chain \u00b7 entry " + seq +
			(run.approved_spec_digest ? " \u00b7 spec digest bound at approval" : "");
		strip.appendChild(text);
		strip.dataset.tip = "This run's request is committed to the hash chain and its evidence " +
			"verifies offline. Click to open the trail";
		el.parentNode.insertBefore(strip, el);
	}
	el.appendChild(field("Status", null, badge(run.status)));
	const runField = field("Run", shortId(run.id), null, run.id);
	runField.querySelector(".value").appendChild(copyButton(run.id, "Copy the full run id"));
	el.appendChild(runField);
	if (!run.tool || run.tool === "ansible") {
		const pb = field("Playbook", baseName(run.playbook) || (run.playbook || ""), null, run.playbook || "");
		const value = pb.querySelector(".value");
		if (run.project_id && run.playbook) {
			value.textContent = "";
			const link = document.createElement("button");
			link.type = "button";
			link.className = "linkish";
			link.textContent = baseName(run.playbook) || run.playbook;
			link.dataset.tip = "View " + run.playbook + " from the project checkout";
			link.addEventListener("click", () => openFileViewer(run.project_id, run.playbook));
			value.appendChild(link);
		}
		if (run.playbook) value.appendChild(copyButton(run.playbook, "Copy the playbook path"));
		el.appendChild(pb);
	} else {
		el.appendChild(field("Tool", null, toolBadgeEl(run)));
		el.appendChild(field(run.tool === "terraform" || run.tool === "opentofu" ? "Directory" : "Command",
			toolLabel(run), null, run.command || ""));
	}
	if (run.commit_sha) {
		// The exact revision the run executed, the anchor of "prove every change": show it short with
		// the full value on hover and a copy control, the way the run id and spec digest are shown.
		const commit = field("Commit", run.commit_sha.slice(0, 12), null, run.commit_sha);
		commit.querySelector(".value").appendChild(copyButton(run.commit_sha, "Copy the full commit"));
		el.appendChild(commit);
	}
	if (run.queue) {
		el.appendChild(field("Queue", run.queue));
	}
	if (run.image) {
		const image = field("Image", run.image + " (" + imagePinLabel(run) + ")", null, run.image);
		image.querySelector(".value").dataset.tip = imagePinned(run.image)
			? "The image was resolved to this digest when the run was submitted, and the run executes " +
				"by it. An approval binds it."
			: "The registry did not answer when the run was submitted, so the run is bound to this tag. " +
				"The outcome records the digest that was pulled.";
		image.querySelector(".value").appendChild(copyButton(run.image, "Copy the image reference"));
		el.appendChild(image);
	}
	if (run.image_digest) {
		const pulled = field("Pulled", shortId(run.image_digest), null, run.image_digest);
		pulled.querySelector(".value").appendChild(copyButton(run.image_digest, "Copy the pulled digest"));
		el.appendChild(pulled);
	}
	if (run.inventory_snapshot) {
		const snap = field("Inventory snapshot", inventorySnapshotLabel(run));
		snap.querySelector(".value").dataset.tip = run.inventory_snapshot.dynamic
			? "A dynamic source resolves at execution. The approval binds its definition, and the " +
				"outcome records the hosts it resolved to."
			: run.inventory_resolution
				? "The composed inventory as it resolved when the run was submitted, its hosts with " +
					"their variables. The run executes this snapshot, and an approval binds it."
				: "The inventory as it was when the run was submitted. The run executes this snapshot, " +
					"and an approval binds it.";
		el.appendChild(snap);
	}
	if (run.plan_sha256) {
		const plan = field("Plan file", shortId("sha256:" + run.plan_sha256), null, run.plan_sha256);
		plan.querySelector(".value").dataset.tip = (run.source === "reconcile"
			? "The plan the drift check saved, which this reconcile carries out. "
			: "The saved plan this apply carries out. ") +
			"An approval binds it, and the apply runs it rather than planning again. A plan the tool " +
			"refuses as stale has to be proposed again.";
		el.appendChild(plan);
	}
	if (run.dry_run) {
		el.appendChild(field("Mode", notChangeFree(run) ? "dry run, not change free" : "dry run"));
	}
	if (run.use_fact_cache) {
		const facts = field("Fact cache", factCacheLabel(run));
		facts.querySelector(".value").dataset.tip = "The play reads facts earlier runs gathered " +
			"instead of gathering them. An approval binds this setting.";
		el.appendChild(facts);
	}
	if (run.risk) {
		el.appendChild(field("Risk", null, riskBadge(run.risk)));
	}
	if (run.reversibility) {
		el.appendChild(field("Undo", null, undoBadge(run.reversibility)));
	}
	renderRiskCallout(run);
	renderWarningCallout(run);
	renderPolicyNotes(run);
	renderFailureCallout(run);
	renderReportCallout(run);
	renderWhatWillRun(run);
	if (run.actor) {
		const who = field("Requested by",
			run.actor + (run.actor_type === "agent" ? " (agent)" : ""), null, run.actor);
		if (run.actor_type === "agent") {
			who.querySelector(".value").dataset.tip =
				"An AI agent's token submitted this run, on a named human's behalf. The chain " +
				"commits that attribution.";
		}
		el.appendChild(who);
	}
	if (run.approved_spec_digest) {
		const bound = field("Approved spec", shortId(run.approved_spec_digest), null,
			run.approved_spec_digest);
		bound.querySelector(".value").dataset.tip =
			"The digest of the exact spec the approver released. The decision entry on the chain " +
			"commits it, and the executor refuses a spec that no longer matches.";
		bound.querySelector(".value").appendChild(
			copyButton(run.approved_spec_digest, "Copy the approved spec digest"));
		el.appendChild(bound);
	}
	if (run.source) {
		const origin = originCellEl(run);
		origin.className = "";
		el.appendChild(field("Origin", null, origin));
	}
	const reported = reportField(run);
	if (reported) {
		el.appendChild(reported);
	}
	if (run.rerun_of) {
		const link = document.createElement("a");
		link.href = "/ui/runs/" + run.rerun_of;
		link.textContent = shortId(run.rerun_of);
		link.title = run.rerun_of;
		link.dataset.tip = "Open the run this replayed";
		el.appendChild(field("Rerun of", null, link));
	}
	if (run.labels && Object.keys(run.labels).length) {
		const wrap = document.createElement("span");
		wrap.className = "value label-wrap";
		labelChipsInto(wrap, run.labels);
		el.appendChild(field("Labels", null, wrap));
	}
	if (run.proposed_from) {
		const link = document.createElement("a");
		link.href = "/ui/runs/" + run.proposed_from;
		link.textContent = shortId(run.proposed_from);
		link.title = run.proposed_from;
		el.appendChild(field(run.source === "reconcile" ? "Proposed from drift check" : "Planned by",
			null, link));
		if (run.limit) {
			el.appendChild(field("Limited to", run.limit));
		}
	}
	if (run.intent) {
		el.appendChild(field("Proposed from request", run.intent));
		if (run.limit) {
			el.appendChild(field("Limited to", run.limit));
		}
	}
	if (run.inventory) {
		const inv = field("Inventory", baseName(run.inventory), null, run.inventory);
		inv.querySelector(".value").appendChild(copyButton(run.inventory, "Copy the inventory path"));
		el.appendChild(inv);
	} else if (run.inventory_id) {
		// A run launched from a stored inventory carries the id, not a path, so the header showed no
		// inventory at all and the run dead-ended. The name is resolved from the inventory list and
		// the link lands filtered on it; until the lookup returns, the link still works unfiltered.
		const link = document.createElement("a");
		const known = inventoryNames && inventoryNames[run.inventory_id];
		link.href = known ? "/ui/inventories?q=" + encodeURIComponent(known) : "/ui/inventories";
		link.textContent = known || "stored inventory";
		link.dataset.tip = "This run ran against a stored inventory. Open it";
		if (!known) {
			resolveInventoryName(run.inventory_id, link);
		}
		// field draws no value span around a node it is handed, so the span is built here. Asking
		// the field for one threw, and the page reported this run as missing and drew no Approve.
		const value = document.createElement("span");
		value.className = "value";
		value.appendChild(link);
		value.appendChild(copyButton(run.inventory_id, "Copy the inventory id"));
		el.appendChild(field("Inventory", null, value));
	}
	if (run.shard_count) {
		el.appendChild(field("Shards", String(run.shard_count)));
	}
	if (run.claimed_by) {
		const worker = document.createElement("a");
		worker.href = "/ui/workers";
		worker.textContent = run.claimed_by;
		worker.dataset.tip = "The executor that claimed this run. Open workers";
		el.appendChild(field("Worker", null, worker));
	}
	if (run.exit_code !== undefined && run.exit_code !== null) {
		el.appendChild(field("Exit", String(run.exit_code)));
	}
	if (run.started_at) {
		// When the run actually began, absolute for a ticket with the readable form on hover. The
		// header showed only a computed duration before, never the wall-clock time it ran.
		const started = field("Started", relTime(run.started_at), null, run.started_at);
		started.querySelector(".value").dataset.tip = exactTime(run.started_at);
		el.appendChild(started);
	}
	if (run.status === "running" && run.started_at) {
		const dur = field("Duration", fmtDuration(run.started_at, new Date().toISOString()));
		const val = dur.querySelector(".value");
		val.classList.add("ticking");
		val.dataset.started = run.started_at;
		el.appendChild(dur);
	} else {
		// A run that never started, rejected or canceled before a worker took it, has no duration, and
		// the field rendered blank. Show it only when there is one.
		const dur = fmtDuration(run.started_at, run.ended_at);
		if (dur) {
			el.appendChild(field("Duration", dur));
		}
	}
	el.hidden = false;
	updateActions(run);
}

// field builds a labeled field, using node when provided otherwise a text value.
function field(label, value, node, title) {
	const f = document.createElement("div");
	f.className = "field";
	const l = document.createElement("span");
	l.className = "label";
	l.textContent = label;
	f.appendChild(l);
	if (node) {
		f.appendChild(node);
	} else {
		const v = document.createElement("span");
		v.className = "value";
		v.textContent = value;
		if (title) v.title = title;
		f.appendChild(v);
	}
	return f;
}

