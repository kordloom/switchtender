// Integration test for the project create dialog, which carries the same duplicate-submit defect the
// credential dialog did: a create writes a new project, so a fast double submit stored it twice. The
// submit is now guarded so a second submit while the first is still posting is dropped, and the
// button comes back once the request settles, since a modal save stays on the page. The form is
// submitted the way a reader double clicks Save, and the assertion is how many projects were created.
import { test } from "node:test";
import assert from "node:assert/strict";

import { fire } from "./dom.mjs";
import { deferred, reply } from "./net.mjs";
import { loadPage } from "./pages.mjs";
import { ALL_PARTS } from "./loader.mjs";

test("the project form creates one project however fast Save is clicked", async () => {
	const gate = deferred();
	let creates = 0;
	const routes = {
		// The credential pickers load their options when the form is wired.
		"/v1/credentials": reply({ credentials: [] }),
		"/v1/projects": (req) => {
			if (req.method === "POST") { creates++; return gate.promise; }
			return reply({ projects: [] });
		},
	};
	const { app, document, net, clock } = loadPage("projects", { parts: ALL_PARTS, routes });
	app.wireProjectForm();
	// Let the wire-time credential lookups settle before the form is used.
	await clock.flush();

	const form = document.getElementById("project-form");
	const button = form.querySelector('button[type="submit"]');
	document.getElementById("project-name").value = "web";
	document.getElementById("project-repo").value = "https://example.com/web.git";

	const events = [fire(form, "submit"), fire(form, "submit"), fire(form, "submit")];

	assert.equal(creates, 1, "a repeat submit created the project a second time");
	assert.equal(button.disabled, true, "the Save button stayed live while the project was saving");
	assert.deepEqual(events.map((e) => e.defaultPrevented), [true, true, true]);

	gate.resolve(reply({ id: "proj-1" }));
	await clock.flush();
	assert.equal(creates, 1);
	// A modal save stays on the page, so the button comes back for the next project.
	assert.equal(button.disabled, false, "a saved project left the Save button dead");
	assert.equal(document.getElementById("project-status").textContent, "Saved.");
	net.assertClean();
});

test("the project form shows how long an approval lasts and sends what it shows", async () => {
	const stored = { id: "proj_1", name: "web", repo_url: "https://example.com/web.git", install_deps: true,
		created_at: "2026-08-17T12:00:00Z" };
	const tests = [
		// Test 0: A project that sets none shows the default.
		{ Stored: undefined, WantShown: "24", WantSent: 24 },
		// Test 1: A project's own limit is shown and kept.
		{ Stored: 72, WantShown: "72", WantSent: 72 },
		// Test 2: Zero is no limit, not a missing one, so an edit never turns it back on.
		{ Stored: 0, WantShown: "0", WantSent: 0 },
		// Test 3: A new limit is sent as a number.
		{ Stored: 72, Type: "8", WantShown: "72", WantSent: 8 },
		// Test 4: An emptied field is left out, never sent as zero, which would lift the limit.
		{ Stored: 72, Type: "", WantShown: "72", WantSent: undefined },
	];
	for (const [i, tc] of tests.entries()) {
		const { app, document, net, clock } = loadPage("projects", { parts: ALL_PARTS, routes: [
			[/^\/v1\/credentials$/, reply({ credentials: [] })],
			[/^\/v1\/projects/, reply({ projects: [] })],
		] });
		app.wireProjectForm();
		await clock.flush();
		app.openProjectEdit({ ...stored, approval_max_age_hours: tc.Stored });
		const field = document.getElementById("project-approval-age");
		assert.equal(String(field.value), tc.WantShown, "test " + i + " shown");
		if (tc.Type !== undefined) field.value = tc.Type;
		fire(document.getElementById("project-form"), "submit");
		await clock.flush();
		const puts = net.calls.filter((c) => c.method === "PUT");
		assert.equal(puts.length, 1, "test " + i + " saved once");
		assert.equal(JSON.parse(puts[0].body).approval_max_age_hours, tc.WantSent, "test " + i + " sent");
	}
});

test("New project starts on the default approval limit after an edit", async () => {
	const { app, document, clock } = loadPage("projects", { parts: ALL_PARTS, routes: [
		[/^\/v1\/credentials$/, reply({ credentials: [] })],
	] });
	app.wireModal("project");
	app.wireProjectForm();
	await clock.flush();
	app.openProjectEdit({ id: "proj_1", name: "web", repo_url: "r", approval_max_age_hours: 0 });
	fire(document.getElementById("project-open"), "click");
	assert.equal(String(document.getElementById("project-approval-age").value), "24",
		"a new project took the last one's lifted limit");
});

test("the project drawer reads a limit, the default, and no limit apart", () => {
	const { app } = loadPage("projects", { parts: ALL_PARTS, routes: {} });
	assert.equal(app.projectApprovalAge({ approval_max_age_hours: 72 }), "72h");
	assert.equal(app.projectApprovalAge({}), "24h");
	assert.equal(app.projectApprovalAge({ approval_max_age_hours: 0 }), "No limit");
});
