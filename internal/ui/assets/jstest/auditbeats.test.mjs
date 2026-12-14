// Tests for the audit page's Show span beats toggle. An install with span beats on writes one every
// cadence, and the table showed every row it was handed, so on the demo the first page was ninety
// heartbeats and the changes a reader came for sat below them. The page asks the server to leave the
// beats out by default, so the page size and the truncation notice count only rows the table holds,
// and the toggle brings them back.
import { test } from "node:test";
import assert from "node:assert/strict";

import { loadPage } from "./pages.mjs";
import { reply } from "./net.mjs";
import { fire } from "./dom.mjs";
import { sandboxOf } from "./loader.mjs";

// change is one ordinary audit entry the table can render.
const change = {
	seq: 7, at: "2026-08-11T09:00:00Z", actor: "root", method: "POST", path: "/v1/runs/run_7",
	hash: "abcdef0123456789",
};

// mountAudit loads the audit page at search against one trail answer.
async function mountAudit(search, entries) {
	const page = loadPage("audit", {
		search,
		routes: { "/v1/audit": reply({ entries, count: entries.length }) },
	});
	await page.app.loadAudit();
	await page.clock.flush();
	return page;
}

test("the audit page hides span beats unless asked", async () => {
	const page = await mountAudit("", [change]);
	assert.equal(page.net.urls.length, 1);
	assert.match(page.net.urls[0], /exclude_beats=true/, "beats were not left out by default");
	const toggle = page.document.getElementById("audit-beats");
	assert.ok(toggle, "the page has no Show span beats toggle");
	assert.equal(toggle.checked, false);
});

test("beats=1 shows them and checks the toggle", async () => {
	const page = await mountAudit("?beats=1", [change]);
	assert.doesNotMatch(page.net.urls[0], /exclude_beats/, "beats were left out when asked for");
	assert.equal(page.document.getElementById("audit-beats").checked, true);
});

test("the toggle reloads the page with the other choice and keeps the search", async () => {
	const page = await mountAudit("?q=run_7", [change]);
	const toggle = page.document.getElementById("audit-beats");
	toggle.checked = true;
	fire(toggle, "change");
	const location = sandboxOf(page.app).location;
	assert.equal(location.navigations.at(-1), "/ui/audit?q=run_7&beats=1");

	const shown = await mountAudit("?beats=1", [change]);
	const off = shown.document.getElementById("audit-beats");
	off.checked = false;
	fire(off, "change");
	assert.equal(sandboxOf(shown.app).location.navigations.at(-1), "/ui/audit");
});

test("a trail of nothing but beats says the beats are hidden rather than that it is empty", async () => {
	const page = await mountAudit("", []);
	const status = page.document.getElementById("status").textContent;
	assert.match(status, /Span beats are hidden/, status);
	assert.doesNotMatch(status, /No audit entries yet/, status);
});
