package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// navBlock captures the main link row of a page's top bar, and navEntry one link inside it.
var (
	navBlock = regexp.MustCompile(`(?s)<nav class="nav-links" aria-label="Main">(.*?)</nav>`)
	navEntry = regexp.MustCompile(`<a href="([^"]+)"[^>]*>([^<]+)</a>`)
)

// navPages lists every page a visitor can land on: the hand-written pages, the in-browser tools,
// and the generated docs. The 404 page carries no bar by design.
func navPages(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..", "site")
	var pages []string
	for _, pattern := range []string{"*.html", filepath.Join("*", "index.html"), filepath.Join("docs", "*.html")} {
		found, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatalf("Glob(%s) error = %v", pattern, err)
		}
		pages = append(pages, found...)
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range pages {
		if filepath.Base(p) == "404.html" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) < 60 {
		t.Fatalf("found %d site pages, expected the landing pages, tools, and docs", len(out))
	}
	return out
}

// TestEveryPageCarriesTheOneNav holds every page to the same top bar: the same entries, in the
// same order, pointing at the same places. The bar was once written into each page by hand and
// drifted into five different sets, so a visitor moving from the home page to pricing watched it
// reorder and lose entries.
func TestEveryPageCarriesTheOneNav(t *testing.T) {
	t.Parallel()
	var want []string
	for _, l := range navLinks {
		want = append(want, l.Label+" "+l.Href)
	}
	for testNum, path := range navPages(t) {
		t.Run(fmt.Sprintf("test %d %s", testNum, filepath.Base(path)), func(t *testing.T) {
			t.Parallel()
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile() error = %v", err)
			}
			block := navBlock.FindSubmatch(src)
			if block == nil {
				t.Fatalf("%s carries no shared top bar", path)
			}
			var got []string
			for _, m := range navEntry.FindAllSubmatch(block[1], -1) {
				got = append(got, string(m[2])+" "+string(m[1]))
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("%s top bar differs from the shared one (-want +got):\n%s", path, diff)
			}
		})
	}
}

// TestFillChromeReplacesOnlyBetweenMarkers checks that a refresh rewrites the bar and footer and
// leaves the rest of the page as its author wrote it.
func TestFillChromeReplacesOnlyBetweenMarkers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		In          string
		WantContain []string
		WantErr     bool
	}{{ // Test 0: Both marker pairs are filled and the text around them is kept.
		In:          "<body>" + navOpen + "old" + navClose + "<main>kept</main>" + footOpen + footClose + "</body>",
		WantContain: []string{"<main>kept</main>", `aria-current="page">Pricing</a>`, `<h4>Company</h4>`},
	}, { // Test 1: A page without markers is returned unchanged.
		In:          "<body>plain</body>",
		WantContain: []string{"<body>plain</body>"},
	}, { // Test 2: An opened and never closed marker is an error.
		In:      "<body>" + navOpen + "dangling</body>",
		WantErr: true,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			got, err := fillChrome("site/pricing.html", test.In)
			if (err != nil) != test.WantErr {
				t.Fatalf("fillChrome() error = %v, want error %v", err, test.WantErr)
			}
			for _, w := range test.WantContain {
				if !strings.Contains(got, w) {
					t.Errorf("fillChrome() result lacks %q", w)
				}
			}
		})
	}
}

// inlineScript matches a script element with no src attribute that is not JSON-LD data.
var inlineScript = regexp.MustCompile(`<script(?:\s+(?:type="(?:text/javascript|module)"|defer|async))*\s*>`)

// TestNoPageRunsAnInlineScript guards the Content-Security-Policy in site/_headers, which allows
// scripts only from the site itself: an inline script ships, and then silently does nothing.
func TestNoPageRunsAnInlineScript(t *testing.T) {
	headers, err := os.ReadFile(filepath.Join("..", "..", "site", "_headers"))
	if err != nil {
		t.Fatalf("ReadFile(_headers) error = %v", err)
	}
	directive := regexp.MustCompile(`script-src ([^;]+)`).FindSubmatch(headers)
	if directive == nil || strings.Contains(string(directive[1]), "'unsafe-inline'") {
		t.Fatalf("_headers script-src = %q, want one that blocks inline scripts; revisit this test", directive)
	}
	pages := append(navPages(t), filepath.Join("..", "..", "site", "404.html"))
	for _, page := range pages {
		body, err := os.ReadFile(page)
		if err != nil {
			t.Fatalf("ReadFile(%s) error = %v", page, err)
		}
		if loc := inlineScript.FindIndex(body); loc != nil {
			t.Errorf("%s has an inline script at byte %d, which the CSP blocks; move it to a file", page, loc[0])
		}
	}
}
