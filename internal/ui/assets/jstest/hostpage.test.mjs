// Tests for the host page helpers in 18-host-page.js: the status badge and the sync interval
// wording.
import { test } from "node:test";
import assert from "node:assert/strict";
import { loadParts } from "./loader.mjs";
import { loadPage } from "./pages.mjs";

// 08-auth-status.js carries the shared duration formatter that fmtSeconds delegates to, so the
// host page cannot be evaluated without it. The shipped app.js concatenates every part.
const app = loadParts(["01-boot.js", "08-auth-status.js", "16-runs-list.js", "18-host-page.js"]);

test("badge builds a status span with underscores read as spaces", () => {
	const tests = [
		// Test 0: A one word status.
		{ In: "running", WantClass: "badge running", WantText: "running" },
		// Test 1: Underscores become spaces in the label but stay in the class.
		{ In: "pending_approval", WantClass: "badge pending_approval", WantText: "pending approval" },
		// Test 2: Every underscore is replaced, not just the first.
		{ In: "a_b_c", WantClass: "badge a_b_c", WantText: "a b c" },
	];
	for (const [i, tc] of tests.entries()) {
		const span = app.badge(tc.In);
		assert.equal(span.tagName, "SPAN", "test " + i);
		assert.equal(span.className, tc.WantClass, "test " + i);
		assert.equal(span.textContent, tc.WantText, "test " + i);
	}
});

test("fmtInterval renders the largest whole unit that fits", () => {
	const tests = [
		{ In: 3600, Want: "hour" }, // Test 0: Exactly one hour.
		{ In: 7200, Want: "2 hours" }, // Test 1: Whole hours.
		{ In: 86400, Want: "24 hours" }, // Test 2: A day is still hours.
		{ In: 60, Want: "minute" }, // Test 3: Exactly one minute.
		{ In: 300, Want: "5 minutes" }, // Test 4: Whole minutes.
		{ In: 90, Want: "90 seconds" }, // Test 5: Not a whole minute.
		{ In: 45, Want: "45 seconds" }, // Test 6: Under a minute.
	];
	for (const [i, tc] of tests.entries()) {
		assert.equal(app.fmtInterval(tc.In), tc.Want, "test " + i);
	}
});

test("the host summary counts failures from the field the API actually returns", () => {
	// The rows carry worst, not outcome. Counting a nonexistent field made Failures read zero and
	// Success rate 100% while the table below showed red failed chips: three views of one host
	// disagreed on the demo's first click.
	const host = app.document.createElement("div");
	host.id = "host-summary";
	app.document.body.appendChild(host);
	app.renderHostSummary("web01", [
		{ worst: "failed", changed: 1, duration_seconds: 2 },
		{ worst: "unreachable", changed: 0, duration_seconds: 1 },
		{ worst: "ok", changed: 3, duration_seconds: 4 },
		{ worst: "changed", changed: 2, duration_seconds: 3 },
	]);
	const text = host.textContent;
	assert.ok(text.includes("2") && text.includes("Failures"),
		"two of four runs went bad on this host; the card said: " + text);
	assert.ok(text.includes("50%"),
		"success rate should be 50%, not 100%; the card said: " + text);
});

// A fire that started no run used to leave the Last run cell reading "never", or linking an older run
// as though it were the latest, while the reason sat in the server log.
test("the last run cell says a fire did not run, why, and links the last run that did", () => {
	const tests = [
		// Test 0: A failed fire after an earlier run shows the reason and keeps the link.
		{
			In: { last_run_at: "2026-09-29T04:21:00Z", last_run_id: "run_prev",
				last_error: "credential has no secret yet: \"Demo Credential\"" },
			WantText: ["did not run", "credential has no secret yet", "Last run that started"],
			WantHref: "/ui/runs/run_prev",
		},
		// Test 1: A failed first fire has no earlier run to link.
		{
			In: { last_run_at: "2026-09-29T04:21:00Z", last_error: "dispatcher unavailable" },
			WantText: ["did not run", "dispatcher unavailable"],
			WantHref: null,
		},
		// Test 2: A fire that started a run links it, and says nothing failed.
		{
			In: { last_run_at: "2026-09-29T04:21:00Z", last_run_id: "run_ok" },
			WantText: [],
			WantHref: "/ui/runs/run_ok",
			WantNot: "did not run",
		},
		// Test 3: A schedule that never fired says so.
		{ In: {}, WantText: ["never"], WantHref: null, WantNot: "did not run" },
	];
	for (const [i, tc] of tests.entries()) {
		const cell = app.scheduleLastCell(tc.In);
		for (const want of tc.WantText) {
			assert.ok(cell.textContent.includes(want), "test " + i + ": " + cell.textContent);
		}
		if (tc.WantNot) {
			assert.ok(!cell.textContent.includes(tc.WantNot), "test " + i + ": " + cell.textContent);
		}
		const link = cell.querySelector("a");
		assert.equal(link ? link.getAttribute("href") : null, tc.WantHref, "test " + i);
	}
});

// A Terraform check records its working directory as the host. The server serves a page for one named
// /srv/tf/net or ./infra and refuses one with a ".." part, so linking that name led to an error.
test("the drift and fleet tables link a host only when its page can be reached", async () => {
	const hosts = [
		{ In: "/srv/tf/net", WantHref: "/ui/hosts/%2Fsrv%2Ftf%2Fnet" }, // Test 0: An absolute folder.
		{ In: "./infra", WantHref: "/ui/hosts/.%2Finfra" }, // Test 1: A relative folder.
		{ In: "infra/", WantHref: "/ui/hosts/infra%2F" }, // Test 2: A trailing slash.
		{ In: "web..1", WantHref: "/ui/hosts/web..1" }, // Test 3: Dots inside a name are not a part.
		{ In: "../infra", WantHref: null }, // Test 4: A leading parent part.
		{ In: "a/../b", WantHref: null }, // Test 5: A parent part inside.
		{ In: ".", WantHref: null }, // Test 6: A browser rewrites a link to this one.
		{ In: "/", WantHref: null }, // Test 7: No segment to route on.
	];
	const pages = [
		{ page: "drift", route: "/v1/drift", load: (app) => app.loadDrift(),
			row: (host) => ({ host, drifted_tasks: 0, checked_at: "2026-12-21T00:00:00Z", run_id: "run_a" }) },
		{ page: "fleet", route: "/v1/fleet", load: (app) => app.loadFleet(),
			row: (host) => ({ host, failures: 0, total: 1, last_outcome: "ok",
				last_run: "2026-12-21T00:00:00Z" }) },
	];
	for (const p of pages) {
		const { app, document } = loadPage(p.page, {
			routes: { [p.route]: { hosts: hosts.map((h) => p.row(h.In)) } },
		});
		await p.load(app);
		const rows = document.getElementById(p.page).querySelectorAll("tr");
		assert.equal(rows.length, hosts.length, p.page + " rows");
		for (const [i, tc] of hosts.entries()) {
			const cell = rows[i].querySelector("td");
			const link = cell.querySelector("a");
			assert.equal(link ? link.getAttribute("href") : null, tc.WantHref, p.page + " test " + i);
			assert.equal(cell.textContent, app.hostLabel(tc.In), p.page + " test " + i);
		}
	}
});
