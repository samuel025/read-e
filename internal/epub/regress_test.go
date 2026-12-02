package epub_test

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"epub-reader/internal/epub"
)

// minimalEPUB writes a one-chapter book whose chapter file is `file` (a zip name)
// referenced from the OPF as `href`.
func minimalEPUB(t *testing.T, file, href, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "b.epub")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(out)
	add := func(name, content string) {
		w, _ := zw.Create(name)
		w.Write([]byte(content))
	}
	add("mimetype", "application/epub+zip")
	add("META-INF/container.xml", `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)
	add("OEBPS/content.opf", `<?xml version="1.0"?><package version="3.0" xmlns="http://www.idpf.org/2007/opf"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>T</dc:title></metadata><manifest><item id="c" href="`+href+`" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="c"/></spine></package>`)
	add("OEBPS/"+file, body)
	zw.Close()
	out.Close()
	return path
}

func TestChapterWithPercentEncodedHref(t *testing.T) {
	path := minimalEPUB(t, "Chapter 1.xhtml", "Chapter%201.xhtml", `<html><body><p>hello encoded</p></body></html>`)
	r, err := epub.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	html, err := r.ChapterHTML(0)
	if err != nil || !strings.Contains(html, "hello encoded") {
		t.Fatalf("chapter with an encoded href should load, got %q, %v", html, err)
	}
}

func TestSearchSnippetIsValidUTF8(t *testing.T) {
	// "İ" lowercases to two code points, shifting byte offsets; the snippet must not panic or split a rune
	body := `<html><body><p>` + strings.Repeat("İstanbul ", 30) + `needle ` + strings.Repeat("éé", 40) + `</p></body></html>`
	path := minimalEPUB(t, "c.xhtml", "c.xhtml", body)
	r, err := epub.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	res := r.Search("needle")
	if len(res) != 1 || !utf8.ValidString(res[0].Snippet) {
		t.Fatalf("expected one result with a valid snippet, got %+v", res)
	}
}
