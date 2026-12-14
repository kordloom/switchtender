// Tests for the overview's chain check. The verdict is read by admins only, and the overview asked
// for it on every session, so each operator's and viewer's overview left a 403 in the console for a
// tile it then drew nothing in.
import { test } from "node:test";
import assert from "node:assert/strict";

import { loadPage } from "./pages.mjs";
import { reply } from "./net.mjs";
import { sandboxOf } from "./loader.mjs";
import { fire } from "./dom.mjs";

// overviewAs loads the overview as the given role and returns what it asked the server for.
async function overviewAs(role) {
	const page = loadPage("overview", {
		routes: {
			"/v1/runs": reply({ runs: [] }),
			"/v1/fleet": reply({ hosts: [] }),
			"/v1/attention": reply({ counts: {}, items: [] }),
			"/v1/audit/verify": reply({ ok: true, count: 3, anchored: 1 }),
		},
	});
	if (role) sandboxOf(page.app).localStorage.setItem("st_role", role);
	await page.app.loadOverview();
	await page.clock.flush();
	return page.net.urls;
}

test("an operator's overview does not ask for the chain verdict", async () => {
	for (const role of ["operator", "viewer"]) {
		const urls = await overviewAs(role);
		assert.ok(!urls.some((u) => u.includes("/audit/verify")),
			role + " asked for the admin-only chain verdict: " + urls);
		assert.ok(urls.some((u) => u.includes("/v1/runs")), role + " no longer loads runs");
	}
});

test("an admin's overview and an open install still ask for it", async () => {
	for (const role of ["admin", ""]) {
		const urls = await overviewAs(role);
		assert.ok(urls.some((u) => u.includes("/audit/verify")),
			(role || "an open install") + " stopped asking for the chain verdict: " + urls);
	}
});

// chainTile loads the overview as an admin with one canned verify answer, and returns the chain
// tile's label, the class of its value, and its tip.
async function chainTile(answer) {
	const page = loadPage("overview", {
		routes: {
			"/v1/runs": reply({ runs: [] }),
			"/v1/fleet": reply({ hosts: [] }),
			"/v1/attention": reply({ counts: {}, items: [] }),
			"/v1/audit/verify": reply(answer),
		},
	});
	sandboxOf(page.app).localStorage.setItem("st_role", "admin");
	await page.app.loadOverview();
	await page.clock.flush();
	const card = Array.from(page.document.querySelectorAll("#ov-metrics .stat-card"))
		.find((c) => /chain/i.test(c.querySelector(".stat-label").textContent));
	assert.ok(card, "the overview drew no chain tile for " + JSON.stringify(answer));
	return {
		label: card.querySelector(".stat-label").textContent,
		value: card.querySelector(".stat-value").className,
		tip: card.dataset.tip,
	};
}

// chainTileLabel returns the chain tile's label for an anchored chain of count entries.
async function chainTileLabel(count) {
	return (await chainTile({ ok: true, count, anchored: 1 })).label;
}

test("the chain tile counts entries, which is what the verdict counts", async () => {
	// The count is every entry on the chain: each recorded request, reads such as a stream ticket or
	// an import preview among them, each outcome and decision, and each span beat. The tile called
	// all of them changes, so a quiet install whose newest entries are beats read as busy, and one
	// entry read "1 changes".
	assert.equal(await chainTileLabel(1), "Entry on the chain · verified");
	assert.equal(await chainTileLabel(69), "Entries on the chain · verified");
});

// auditBadge mounts the audit page, clicks Verify against the same canned answer, and returns the
// badge it drew.
async function auditBadge(answer) {
	const page = loadPage("audit", { routes: { "/v1/audit/verify": reply(answer) } });
	page.app.wireAudit();
	fire(page.document.getElementById("audit-verify"), "click");
	await page.clock.flush();
	return page.document.getElementById("audit-badge");
}

test("the overview tile and the audit page reach the same verdict", async () => {
	// The tile said "verified" in green whenever the links recomputed, while the audit page warned the
	// same chain was not anchored, and it read an unsatisfied anchor as "Chain BROKEN at 0" while the
	// audit page named the anchor. Both now read their words and color from chainVerdict.
	const cases = [
		{
			answer: { ok: true, count: 412, anchored: 2 },
			label: "Entries on the chain · verified", value: "ok", chip: "ok",
		},
		{
			answer: { ok: true, count: 412, anchored: 0 },
			label: "Entries on the chain · intact, not anchored", value: "changed", chip: "warn",
		},
		{
			answer: { ok: false, count: 412, broke_at: 17, anchored: 1 },
			label: "Entries on the chain · tampered at entry 17", value: "failed", chip: "failed",
		},
		{
			answer: {
				ok: false, count: 412, broke_at: 0, anchored: 2,
				anchor_problems: ["anchor_7: the chain is shorter than the anchored size 500"],
			},
			label: "Entries on the chain · an anchor is unsatisfied", value: "failed", chip: "failed",
		},
		{
			answer: { ok: true, count: 0, anchored: 0 },
			label: "Nothing on the chain yet", value: "changed", chip: "warn",
		},
	];
	for (const c of cases) {
		const tile = await chainTile(c.answer);
		const badge = await auditBadge(c.answer);
		const name = JSON.stringify(c.answer);
		assert.equal(tile.label, c.label, name);
		assert.doesNotMatch(tile.label, /BROKEN at 0|entry 0/, name);
		const tones = ["ok", "changed", "failed"].filter((t) => tile.value.split(" ").includes(t));
		assert.deepEqual(tones, [c.value], name);
		assert.equal(badge.className, "chip " + c.chip, name);
		// The tile's tip is the audit page's badge word for word, so the two cannot drift apart.
		assert.equal(tile.tip, badge.textContent + ". Click for the trail", name);
	}
});
