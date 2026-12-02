// Docs pages: close the sidebar after a link is tapped, and open the top bar's menu on phones.
// Inline scripts are blocked by the site's Content-Security-Policy, so this has to be a file.
document.addEventListener("click", (e) => {
	if (e.target.closest(".dside a")) document.querySelector(".dside")?.classList.remove("open");
});
const nav = document.getElementById("nav");
const toggle = document.getElementById("nav-toggle");
toggle?.addEventListener("click", () => toggle.setAttribute("aria-expanded", nav.classList.toggle("open")));
