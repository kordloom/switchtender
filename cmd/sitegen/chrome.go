package main

import (
	"bytes"
	"html/template"
	"path/filepath"
)

// navLink is one entry in the site's top bar.
type navLink struct {
	// Label is the text the bar shows.
	Label string
	// Href is where the entry points, the same on every page.
	Href string
}

// footLink is one entry in a footer column.
type footLink struct {
	// Label is the text the footer shows.
	Label string
	// Href is where the entry points.
	Href string
}

// footColumn is one titled column of footer links.
type footColumn struct {
	// Title heads the column.
	Title string
	// Links are the column's entries in display order.
	Links []footLink
}

// navLinks is the one top bar every page carries, in the order a visitor reads the story: what
// it proves, how to move onto it, what it does, how it compares, what it costs, the agent story,
// then the reference. The bar used to be written into each page by hand and drifted into five
// different orders and sets, so it now comes from here and nowhere else.
var navLinks = []navLink{
	{Label: "Proof", Href: "/#proof"},
	{Label: "Migrate", Href: "/#migrate"},
	{Label: "Features", Href: "/#features"},
	{Label: "Compare", Href: "/#compare"},
	{Label: "Pricing", Href: "/pricing"},
	{Label: "Agents", Href: "/agents"},
	{Label: "Docs", Href: "/docs/"},
}

// footColumns is the one footer every hand-written page carries.
var footColumns = []footColumn{
	{Title: "Product", Links: []footLink{
		{Label: "Get started", Href: "/get-started"},
		{Label: "Pricing", Href: "/pricing"},
		{Label: "Agents", Href: "/agents"},
		{Label: "Docs", Href: "/docs/"},
		{Label: "Live demo", Href: "https://demo.switchtender.com"},
		{Label: "GitHub", Href: "https://github.com/kordloom/switchtender"},
	}},
	{Title: "Compare", Links: []footLink{
		{Label: "Side by side", Href: "/docs/comparison"},
		{Label: "vs AWX", Href: "/awx-alternative"},
		{Label: "vs AAP", Href: "/aap-alternative"},
		{Label: "vs Ascender", Href: "/ascender-alternative"},
		{Label: "vs Semaphore", Href: "/semaphore-alternative"},
		{Label: "vs Rundeck", Href: "/rundeck-alternative"},
		{Label: "vs Jenkins", Href: "/jenkins-alternative"},
	}},
	{Title: "Move over", Links: []footLink{
		{Label: "Migration Program", Href: "/migration"},
		{Label: "Off Chef", Href: "/chef-eol"},
		{Label: "Off Puppet", Href: "/moving-off-puppet"},
		{Label: "Switching from AWX", Href: "/docs/switching-from-awx"},
	}},
	{Title: "Company", Links: []footLink{
		{Label: "Contact", Href: "/contact"},
		{Label: "Procurement", Href: "/procurement"},
		{Label: "Continuity", Href: "/docs/continuity"},
		{Label: "Privacy", Href: "/privacy"},
		{Label: "Terms", Href: "/terms"},
		{Label: "Refunds", Href: "/refund"},
		{Label: "License", Href: "https://github.com/kordloom/switchtender/blob/main/LICENSE"},
	}},
}

// navMarkers and footMarkers bracket the shared top bar and footer inside a hand-written page.
const (
	navOpen   = "<!-- st:nav -->"
	navClose  = "<!-- /st:nav -->"
	footOpen  = "<!-- st:footer -->"
	footClose = "<!-- /st:footer -->"
)

// navHTML is the top bar. Current marks the entry for the page being rendered.
const navHTML = `
	<header class="nav" id="nav">
		<div class="wrap nav-inner">
			<a class="brand" href="/" aria-label="SwitchTender home"><img src="/assets/logo-train-tracks-dark.png" alt="SwitchTender" class="brand-train"><span class="brand-word">SwitchTender</span></a>
			<nav class="nav-links" aria-label="Main">
				{{- range .Links}}
				<a href="{{.Href}}"{{if eq .Href $.Current}} aria-current="page"{{end}}>{{.Label}}</a>
				{{- end}}
			</nav>
			<div class="nav-cta">
				<a class="ghost" href="https://github.com/kordloom/switchtender">GitHub</a>
				<a class="btn" href="/get-started">Get started</a>
			</div>
			<button class="nav-toggle" id="nav-toggle" aria-label="Menu" aria-controls="nav" aria-expanded="false">
				<svg viewBox="0 0 24 24" width="22" height="22" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><line x1="3" y1="7" x2="21" y2="7"/><line x1="3" y1="12" x2="21" y2="12"/><line x1="3" y1="17" x2="21" y2="17"/></svg>
			</button>
		</div>
	</header>
	`

// footHTML is the footer: the brand and license line on the left, link columns on the right.
const footHTML = `
	<footer class="footer">
		<div class="wrap footer-grid">
			<div class="foot-brand">
				<a class="brand" href="/" aria-label="SwitchTender home"><img src="/assets/logo-train-tracks-dark.png" alt="SwitchTender" class="brand-train"><span class="brand-word">SwitchTender</span></a>
				<p class="foot-note">Source-available. BSL 1.1. Self-host free.</p>
				<p class="foot-maker">A <a href="https://kordloom.com">KordLoom</a> product</p>
			</div>
			{{- range .}}
			<nav class="foot-col" aria-label="{{.Title}}">
				<h4>{{.Title}}</h4>
				{{- range .Links}}
				<a href="{{.Href}}">{{.Label}}</a>
				{{- end}}
			</nav>
			{{- end}}
		</div>
		<div class="wrap foot-legal">SwitchTender&trade; is a trademark of KordLoom LLC. Copyright 2026 KordLoom LLC.</div>
	</footer>
	`

var (
	navTmpl  = template.Must(template.New("nav").Parse(navHTML))
	footTmpl = template.Must(template.New("foot").Parse(footHTML))
)

// pageCurrent maps a hand-written page to the top bar entry it belongs under. A page missing here
// marks no entry.
var pageCurrent = map[string]string{
	"pricing.html": "/pricing",
	"agents.html":  "/agents",
}

// renderNav renders the top bar with the entry whose Href equals current marked as the page.
func renderNav(current string) (string, error) {
	var buf bytes.Buffer
	err := navTmpl.Execute(&buf, map[string]any{"Links": navLinks, "Current": current})
	return buf.String(), err
}

// renderFoot renders the shared footer.
func renderFoot() (string, error) {
	var buf bytes.Buffer
	err := footTmpl.Execute(&buf, footColumns)
	return buf.String(), err
}

// fillChrome refreshes the top bar and footer inside one hand-written page's text.
func fillChrome(path, text string) (string, error) {
	nav, err := renderNav(pageCurrent[filepath.Base(path)])
	if err != nil {
		return "", err
	}
	foot, err := renderFoot()
	if err != nil {
		return "", err
	}
	text, err = fillMarkers(path, text, navOpen, navClose, nav)
	if err != nil {
		return "", err
	}
	return fillMarkers(path, text, footOpen, footClose, foot)
}

// docsNav renders the top bar for a generated docs page, with Docs marked as the page.
func docsNav() template.HTML {
	nav, err := renderNav("/docs/")
	if err != nil {
		panic("sitegen: docs nav: " + err.Error())
	}
	return template.HTML(nav)
}
