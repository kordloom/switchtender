// Docs pages: close the sidebar after a link is tapped, open the top bar's menu on phones, and on
// phones scroll the one-row page list so the current page is in view.
// Inline scripts are blocked by the site's Content-Security-Policy, so this has to be a file.
document.addEventListener("click", (e) => {
	if (e.target.closest(".dside a")) document.querySelector(".dside")?.classList.remove("open");
});
const nav = document.getElementById("nav");
const toggle = document.getElementById("nav-toggle");
toggle?.addEventListener("click", () => toggle.setAttribute("aria-expanded", nav.classList.toggle("open")));
const active = document.querySelector(".dside a.active");
const row = active?.parentElement;
const center = () => {
	if (!row || row.scrollWidth <= row.clientWidth) return;
	const a = active.getBoundingClientRect(), r = row.getBoundingClientRect();
	row.scrollLeft += a.left - r.left - (r.width - a.width) / 2;
};
center();
// Web fonts change the chip widths after first paint, so center again once they are in.
document.fonts?.ready.then(center);
