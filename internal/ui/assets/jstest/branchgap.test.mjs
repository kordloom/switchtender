// Tests for what an approver is told about the commit an approval covers: which commit it is, how far
// the branch has moved past it, and what that means for the work the approval releases.
import { test } from "node:test";
import assert from "node:assert/strict";

import { ALL_PARTS } from "./loader.mjs";
import { reply } from "./net.mjs";
import { loadPage } from "./pages.mjs";

const PIN = "abc123def4567890abc123def4567890abc123de";

test("the commit line says how far the branch moved and what the approval then runs", () => {
	const { app } = loadPage("runs", { parts: ALL_PARTS, routes: {} });
	const tests = [
		// Test 0: The branch still points at the commit.
		{ Gap: { state: "current", branch: "main" }, Workflow: true,
			Want: "Approving abc123def456, the newest commit on the branch." },
		// Test 1: A workflow's steps run the approved commit past any push.
		{ Gap: { state: "ahead", branch: "main", ahead: 3 }, Workflow: true,
			Want: "Approving abc123def456, branch is 3 ahead. The steps run the approved commit, not the newer code." },
		// Test 2: A run approved on its own refuses a branch that moved, so the approver is told.
		{ Gap: { state: "ahead", branch: "main", ahead: 1 }, Workflow: false,
			Want: "Approving abc123def456, branch is 1 ahead. The run will refuse to start because the branch moved, so submit it again." },
		// Test 3: A force push dropped a workflow's commit.
		{ Gap: { state: "gone", branch: "main" }, Workflow: true,
			Want: "Approving abc123def456, which is no longer on main. The steps will refuse to start, so start the workflow again." },
		// Test 4: A force push dropped a run's commit on a project that names no branch.
		{ Gap: { state: "gone" }, Workflow: false,
			Want: "Approving abc123def456, which is no longer on the project's default branch. The run will refuse to start, so submit it again." },
		// Test 5: A branch that could not be read is never shown as one that had not moved.
		{ Gap: { state: "unread" }, Workflow: true,
			Want: "Approving abc123def456. How far the branch has moved could not be read." },
		// Test 6: A commit that comes from a pull request has no branch to compare with.
		{ Gap: undefined, Workflow: true, Want: "Approving abc123def456." },
	];
	for (const [i, tc] of tests.entries()) {
		assert.equal(app.branchGapText(PIN, tc.Gap, tc.Workflow), tc.Want, "test " + i);
	}
	assert.equal(app.branchGapText("", undefined, true), "", "work pinned to nothing names a commit");
});

test("the approval panel, the run page, and needs attention all name the commit", async () => {
	const gap = { state: "ahead", branch: "main", tip: "f".repeat(40), ahead: 3 };
	const panel = loadPage("runs", { parts: ALL_PARTS, routes: [[/^\/v1\/approvals$/, reply({ approvals: [{
		id: "run_gate", run_id: "run_wf", workflow: "release", step: "gate", state_digest: "sha256:shown",
		requested_at: "2026-03-01T12:00:00Z", pinned_commit: PIN, branch_gap: gap }] })]] });
	await panel.app.loadApprovalSteps("");
	assert.match(panel.document.getElementById("approval-steps").textContent,
		/Approving abc123def456, branch is 3 ahead\. The steps run the approved commit/);

	const detail = loadPage("detail");
	detail.app.renderHeader({ id: "run_held", playbook: "site.yml", status: "pending_approval",
		pinned_commit: PIN, branch_gap: gap, risk: { level: "low", reasons: [] } });
	assert.match(detail.document.getElementById("risk-callout").textContent,
		/Approving abc123def456, branch is 3 ahead\. The run will refuse to start/);

	const facts = panel.app.attentionFacts({ kind: "workflow", main: { approval: {
		scope: "run", on_approve: "The workflow starts.", on_deny: "It ends.", pinned_commit: PIN, branch_gap: gap } } });
	assert.match(facts.textContent, /CommitApproving abc123def456, branch is 3 ahead\. The steps run/);
});

test("a workflow's approval says how long it lasts, and one with no limit says nothing", async () => {
	const { app } = loadPage("runs", { parts: ALL_PARTS, routes: {} });
	assert.equal(app.approvalAgeText(24), "Runs if started within 24h of approval.");
	assert.equal(app.approvalAgeText(0), "", "no limit was given an age");
	assert.equal(app.approvalAgeText(undefined), "", "an answer without a limit was given an age");

	// Each place an approver decides from, drawn with a limit and without one.
	for (const hours of [8, undefined]) {
		const seen = {};
		const panel = loadPage("runs", { parts: ALL_PARTS, routes: [[/^\/v1\/approvals$/, reply({ approvals: [{
			id: "run_gate", run_id: "run_wf", workflow: "release", step: "gate", state_digest: "sha256:shown",
			requested_at: "2026-03-01T12:00:00Z", pinned_commit: PIN, approval_max_age_hours: hours }] })]] });
		await panel.app.loadApprovalSteps("");
		seen.panel = panel.document.getElementById("approval-steps").textContent;

		const detail = loadPage("detail");
		detail.app.renderHeader({ id: "run_wf", kind: "pipeline", playbook: "release", status: "pending_approval",
			pinned_commit: PIN, approval_max_age_hours: hours, risk: { level: "low", reasons: [] } });
		seen.page = detail.document.getElementById("risk-callout").textContent;

		seen.attention = panel.app.attentionFacts({ kind: "workflow", main: { approval: { scope: "workflow_step",
			on_approve: "Deploy runs.", on_deny: "It ends.", pinned_commit: PIN,
			approval_max_age_hours: hours } } }).textContent;

		for (const [where, text] of Object.entries(seen)) {
			assert.match(text, /Approving abc123def456/, where + " was not drawn");
			assert.equal(text.includes("Runs if started within 8h of approval."), hours === 8,
				where + " with a limit of " + hours + " reads: " + text);
		}
	}
});
