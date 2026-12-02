package epub

import (
	"archive/zip"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	nethtml "golang.org/x/net/html"
)

type Reader struct {
	zip          *zip.ReadCloser
	resourceBase string               // when set, images are referenced by URL instead of inlined
	files        map[string]*zip.File // lowercased, cleaned name -> entry
	opfDir       string
	manifest     map[string]ManifestItem
	manifestIDs  []string // manifest ids in document order, so cover fallbacks are deterministic
	coverMetaID  string   // <meta name="cover" content="..."> from the OPF
	coverOnce    sync.Once
	spine        []SpineItem
	spineTocID   string
	meta         BookInfo
	toc          []TOCEntry
	chapterWords []int
	wordMu       sync.Mutex
}

var selfClosingRegex = regexp.MustCompile(`(?i)<([a-zA-Z0-9\-:]+)([^>]*?)\s*/>`)
var voidElements = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true,
	"hr": true, "img": true, "input": true, "link": true, "meta": true,
	"param": true, "source": true, "track": true, "wbr": true,
}

func fixSelfClosingTags(html string) string {
	return selfClosingRegex.ReplaceAllStringFunc(html, func(match string) string {
		sub := selfClosingRegex.FindStringSubmatch(match)
		if len(sub) == 3 {
			tagName := strings.ToLower(sub[1])
			if voidElements[tagName] {
				return match
			}
			return fmt.Sprintf("<%s%s></%s>", sub[1], sub[2], sub[1])
		}
		return match
	})
}

type containerXML struct {
	XMLName   xml.Name `xml:"container"`
	Rootfiles struct {
		Rootfile []struct {
			FullPath string `xml:"full-path,attr"`
		} `xml:"rootfile"`
	} `xml:"rootfiles"`
}

type opfPackage struct {
	XMLName  xml.Name    `xml:"package"`
	Metadata opfMetadata `xml:"metadata"`
	Manifest opfManifest `xml:"manifest"`
	Spine    opfSpine    `xml:"spine"`
}

type opfMetadata struct {
	Title    []string `xml:"title"`
	Creator  []string `xml:"creator"`
	Language []string `xml:"language"`
	Meta     []struct {
		Name    string `xml:"name,attr"`
		Content string `xml:"content,attr"`
	} `xml:"meta"`
}

type opfManifest struct {
	Items []struct {
		ID         string `xml:"id,attr"`
		Href       string `xml:"href,attr"`
		MediaType  string `xml:"media-type,attr"`
		Properties string `xml:"properties,attr"`
	} `xml:"item"`
}

type opfSpine struct {
	Toc      string `xml:"toc,attr"`
	Itemrefs []struct {
		IDRef string `xml:"idref,attr"`
	} `xml:"itemref"`
}

type ncxDoc struct {
	XMLName xml.Name `xml:"ncx"`
	NavMap  struct {
		NavPoints []ncxNavPoint `xml:"navPoint"`
	} `xml:"navMap"`
}

type ncxNavPoint struct {
	Label struct {
		Text string `xml:"text"`
	} `xml:"navLabel"`
	Content struct {
		Src string `xml:"src,attr"`
	} `xml:"content"`
	Children []ncxNavPoint `xml:"navPoint"`
}

type navDoc struct {
	XMLName xml.Name `xml:"html"`
	Body    struct {
		Navs []navElement `xml:"nav"`
	} `xml:"body"`
}

type navElement struct {
	Type string  `xml:"type,attr"`
	OL   navList `xml:"ol"`
}

type navList struct {
	Items []navItem `xml:"li"`
}

type navItem struct {
	Link struct {
		Href string `xml:"href,attr"`
		Text string `xml:",chardata"`
	} `xml:"a"`
	SubList *navList `xml:"ol"`
}

func Open(filePath string) (*Reader, error) {
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, fmt.Errorf("open epub zip: %w", err)
	}

	r := &Reader{
		zip:      zr,
		manifest: make(map[string]ManifestItem),
		files:    make(map[string]*zip.File, len(zr.File)),
	}
	for _, f := range zr.File {
		key := strings.ToLower(path.Clean(strings.ReplaceAll(f.Name, "\\", "/")))
		if _, dup := r.files[key]; !dup {
			r.files[key] = f
		}
	}

	opfPath, err := r.parseContainer()
	if err != nil {
		zr.Close()
		return nil, fmt.Errorf("parse container.xml: %w", err)
	}

	r.opfDir = path.Dir(opfPath)
	if r.opfDir == "." {
		r.opfDir = ""
	}

	if err := r.parseOPF(opfPath); err != nil {
		zr.Close()
		return nil, fmt.Errorf("parse OPF: %w", err)
	}

	r.parseTOC()
	r.augmentTOCWithHeadings()

	return r, nil
}

func (r *Reader) Close() error {
	if r.zip != nil {
		return r.zip.Close()
	}
	return nil
}

// Info returns the book's metadata including its cover image (extracted on first use).
func (r *Reader) Info() BookInfo {
	r.coverOnce.Do(func() { r.meta.CoverBase64 = r.CoverImage() })
	return r.meta
}

// Summary is Info without the cover: opening a book for reading does not need to
// read and base64-encode its cover image.
func (r *Reader) Summary() BookInfo {
	return r.meta
}

func (r *Reader) TOC() []TOCEntry {
	return r.toc
}

func (r *Reader) SpineItems() []SpineItem {
	return r.spine
}

func (r *Reader) ChapterHTML(spineIndex int) (string, error) {
	if spineIndex < 0 || spineIndex >= len(r.spine) {
		return "", fmt.Errorf("spine index %d out of range [0, %d)", spineIndex, len(r.spine))
	}

	href := r.spine[spineIndex].Href
	fullPath := r.resolvePath(href)

	data, err := r.readFile(fullPath)
	if err != nil {
		return "", fmt.Errorf("read chapter %q: %w", fullPath, err)
	}

	html := addHeadingIDs(string(data))
	html = fixSelfClosingTags(html)
	html = r.rewriteResources(html, path.Dir(fullPath))

	return html, nil
}

func (r *Reader) CoverImage() string {
	if r.coverMetaID != "" {
		if item, ok := r.manifest[r.coverMetaID]; ok {
			if uri := r.fileToDataURI(r.resolvePath(item.Href)); uri != "" {
				return uri
			}
		}
	}

	for _, id := range r.manifestIDs {
		if item := r.manifest[id]; strings.Contains(item.Properties, "cover-image") {
			if uri := r.fileToDataURI(r.resolvePath(item.Href)); uri != "" {
				return uri
			}
		}
	}

	for _, id := range r.manifestIDs {
		if item := r.manifest[id]; strings.HasPrefix(item.MediaType, "image/") && strings.Contains(strings.ToLower(item.Href), "cover") {
			if uri := r.fileToDataURI(r.resolvePath(item.Href)); uri != "" {
				return uri
			}
		}
	}

	for _, id := range r.manifestIDs {
		if item := r.manifest[id]; strings.HasPrefix(item.MediaType, "image/") {
			if uri := r.fileToDataURI(r.resolvePath(item.Href)); uri != "" {
				return uri
			}
		}
	}

	return ""
}

func (r *Reader) parseContainer() (string, error) {
	data, err := r.readFile("META-INF/container.xml")
	if err != nil {
		return "", err
	}

	var c containerXML
	if err := xml.Unmarshal(data, &c); err != nil {
		return "", fmt.Errorf("unmarshal container.xml: %w", err)
	}

	if len(c.Rootfiles.Rootfile) == 0 {
		return "", fmt.Errorf("no rootfile found in container.xml")
	}

	return c.Rootfiles.Rootfile[0].FullPath, nil
}

func (r *Reader) parseOPF(opfPath string) error {
	data, err := r.readFile(opfPath)
	if err != nil {
		return err
	}

	var pkg opfPackage
	if err := xml.Unmarshal(data, &pkg); err != nil {
		return fmt.Errorf("unmarshal OPF: %w", err)
	}

	if len(pkg.Metadata.Title) > 0 {
		r.meta.Title = pkg.Metadata.Title[0]
	}
	if len(pkg.Metadata.Creator) > 0 {
		r.meta.Author = pkg.Metadata.Creator[0]
	}
	if len(pkg.Metadata.Language) > 0 {
		r.meta.Language = pkg.Metadata.Language[0]
	}

	for _, m := range pkg.Metadata.Meta {
		if m.Name == "cover" && m.Content != "" {
			r.coverMetaID = m.Content
			break
		}
	}

	for _, item := range pkg.Manifest.Items {
		if _, dup := r.manifest[item.ID]; !dup {
			r.manifestIDs = append(r.manifestIDs, item.ID)
		}
		r.manifest[item.ID] = ManifestItem{
			ID:         item.ID,
			Href:       item.Href,
			MediaType:  item.MediaType,
			Properties: item.Properties,
		}
	}

	for _, ref := range pkg.Spine.Itemrefs {
		if item, ok := r.manifest[ref.IDRef]; ok {
			r.spine = append(r.spine, SpineItem{
				IDRef: ref.IDRef,
				Href:  item.Href,
			})
		}
	}
	r.spineTocID = pkg.Spine.Toc
	r.meta.SpineCount = len(r.spine)

	return nil
}

func (r *Reader) parseTOC() {
	// 1. EPUB 3 Navigation Document
	for _, item := range r.manifest {
		if strings.Contains(item.Properties, "nav") {
			navPath := r.resolvePath(item.Href)
			toc, err := r.parseNav(navPath)
			if err == nil && len(toc) > 0 {
				r.toc = toc
				r.resolveSpineIndices(navPath)
				return
			}
		}
	}

	// 2. EPUB 2 NCX by MediaType
	for _, item := range r.manifest {
		if item.MediaType == "application/x-dtbncx+xml" {
			ncxPath := r.resolvePath(item.Href)
			toc, err := r.parseNCX(ncxPath)
			if err == nil && len(toc) > 0 {
				r.toc = toc
				r.resolveSpineIndices(ncxPath)
				return
			}
		}
	}

	// 3. EPUB 2 NCX by Spine.Toc ID
	if r.spineTocID != "" {
		if item, ok := r.manifest[r.spineTocID]; ok {
			ncxPath := r.resolvePath(item.Href)
			toc, err := r.parseNCX(ncxPath)
			if err == nil && len(toc) > 0 {
				r.toc = toc
				r.resolveSpineIndices(ncxPath)
				return
			}
		}
	}

	// 4. Fallback to standard toc.ncx location
	fallbackNCX := r.resolvePath("toc.ncx")
	if toc, err := r.parseNCX(fallbackNCX); err == nil && len(toc) > 0 {
		r.toc = toc
		r.resolveSpineIndices(fallbackNCX)
		return
	}
}

func (r *Reader) parseNav(filePath string) ([]TOCEntry, error) {
	data, err := r.readFile(filePath)
	if err != nil {
		return nil, err
	}

	content := string(data)
	content = strings.ReplaceAll(content, "epub:", "")

	var doc navDoc
	if err := xml.Unmarshal([]byte(content), &doc); err != nil {
		return r.parseNavFallback(data, filePath)
	}

	for _, nav := range doc.Body.Navs {
		if nav.Type == "toc" {
			return r.convertNavList(nav.OL, path.Dir(filePath)), nil
		}
	}

	if len(doc.Body.Navs) > 0 {
		return r.convertNavList(doc.Body.Navs[0].OL, path.Dir(filePath)), nil
	}

	return nil, fmt.Errorf("no toc nav found")
}

func (r *Reader) parseNavFallback(data []byte, filePath string) ([]TOCEntry, error) {
	content := string(data)
	var entries []TOCEntry

	parts := strings.Split(content, "<a ")
	for _, part := range parts[1:] {
		href := extractAttr(part, "href")
		text := extractTextContent(part)
		if href != "" && text != "" {
			entries = append(entries, TOCEntry{
				Title: strings.TrimSpace(text),
				Href:  href,
			})
		}
	}

	return entries, nil
}

func (r *Reader) convertNavList(ol navList, baseDir string) []TOCEntry {
	var entries []TOCEntry
	for _, item := range ol.Items {
		entry := TOCEntry{
			Title: strings.TrimSpace(item.Link.Text),
			Href:  item.Link.Href,
		}
		if item.SubList != nil {
			entry.Children = r.convertNavList(*item.SubList, baseDir)
		}
		if entry.Title != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

func (r *Reader) parseNCX(filePath string) ([]TOCEntry, error) {
	data, err := r.readFile(filePath)
	if err != nil {
		return nil, err
	}

	var doc ncxDoc
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("unmarshal NCX: %w", err)
	}

	return r.convertNCXPoints(doc.NavMap.NavPoints), nil
}

func (r *Reader) convertNCXPoints(points []ncxNavPoint) []TOCEntry {
	var entries []TOCEntry
	for _, p := range points {
		entry := TOCEntry{
			Title: strings.TrimSpace(p.Label.Text),
			Href:  p.Content.Src,
		}
		if len(p.Children) > 0 {
			entry.Children = r.convertNCXPoints(p.Children)
		}
		if entry.Title != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

func (r *Reader) resolveSpineIndices(tocFilePath string) {
	exactHrefToIndex := make(map[string]int)
	cleanZipPathToIndex := make(map[string]int)
	lowerZipPathToIndex := make(map[string]int)
	baseNameToIndex := make(map[string]int)
	baseNameCount := make(map[string]int)

	for i, s := range r.spine {
		cleanHref := s.Href
		if idx := strings.Index(cleanHref, "#"); idx != -1 {
			cleanHref = cleanHref[:idx]
		}
		if unescaped, err := url.PathUnescape(cleanHref); err == nil {
			cleanHref = unescaped
		}
		cleanHref = strings.TrimPrefix(path.Clean(cleanHref), "/")
		exactHrefToIndex[cleanHref] = i

		zipPath := strings.TrimPrefix(path.Clean(r.resolvePath(cleanHref)), "/")
		cleanZipPathToIndex[zipPath] = i
		lowerZipPathToIndex[strings.ToLower(zipPath)] = i

		base := strings.ToLower(path.Base(cleanHref))
		baseNameToIndex[base] = i
		baseNameCount[base]++
	}

	tocDir := path.Dir(tocFilePath)
	r.resolveIndicesRecursive(r.toc, exactHrefToIndex, cleanZipPathToIndex, lowerZipPathToIndex, baseNameToIndex, baseNameCount, tocDir, 0)
}

func (r *Reader) resolveIndicesRecursive(
	entries []TOCEntry,
	exactHrefToIndex map[string]int,
	cleanZipPathToIndex map[string]int,
	lowerZipPathToIndex map[string]int,
	baseNameToIndex map[string]int,
	baseNameCount map[string]int,
	tocDir string,
	fallbackSpineIndex int,
) {
	currentFallback := fallbackSpineIndex
	for i := range entries {
		rawHref := entries[i].Href
		cleanHref := rawHref
		if idx := strings.Index(cleanHref, "#"); idx != -1 {
			cleanHref = cleanHref[:idx]
		}
		if unescaped, err := url.PathUnescape(cleanHref); err == nil {
			cleanHref = unescaped
		}
		cleanHref = strings.TrimPrefix(path.Clean(cleanHref), "/")

		resolvedIndex := -1

		// 1. If cleanHref is empty or ".", it's an intra-document anchor; use parent/fallback spine index
		if cleanHref == "" || cleanHref == "." {
			resolvedIndex = currentFallback
		} else {
			// 2. Exact match against spine item Href
			if idx, ok := exactHrefToIndex[cleanHref]; ok {
				resolvedIndex = idx
			} else if idx, ok := cleanZipPathToIndex[strings.TrimPrefix(path.Clean(path.Join(tocDir, cleanHref)), "/")]; ok {
				// 3. Relative to TOC file directory (standard for EPUB nav & ncx)
				resolvedIndex = idx
			} else if idx, ok := cleanZipPathToIndex[strings.TrimPrefix(path.Clean(r.resolvePath(cleanHref)), "/")]; ok {
				// 4. Relative to OPF directory
				resolvedIndex = idx
			} else if idx, ok := cleanZipPathToIndex[cleanHref]; ok {
				// 5. Direct zip archive path
				resolvedIndex = idx
			} else if idx, ok := lowerZipPathToIndex[strings.ToLower(strings.TrimPrefix(path.Clean(path.Join(tocDir, cleanHref)), "/"))]; ok {
				// 6. Case-insensitive relative to TOC dir
				resolvedIndex = idx
			} else if idx, ok := lowerZipPathToIndex[strings.ToLower(strings.TrimPrefix(path.Clean(r.resolvePath(cleanHref)), "/"))]; ok {
				// 7. Case-insensitive relative to OPF dir
				resolvedIndex = idx
			} else if idx, ok := lowerZipPathToIndex[strings.ToLower(cleanHref)]; ok {
				// 8. Case-insensitive direct zip path
				resolvedIndex = idx
			} else if count, ok := baseNameCount[strings.ToLower(path.Base(cleanHref))]; ok && count == 1 {
				// 9. Base filename match if unique across spine items
				resolvedIndex = baseNameToIndex[strings.ToLower(path.Base(cleanHref))]
			}
		}

		if resolvedIndex >= 0 {
			entries[i].SpineIndex = resolvedIndex
			currentFallback = resolvedIndex
		} else {
			entries[i].SpineIndex = currentFallback
		}

		if len(entries[i].Children) > 0 {
			r.resolveIndicesRecursive(
				entries[i].Children,
				exactHrefToIndex,
				cleanZipPathToIndex,
				lowerZipPathToIndex,
				baseNameToIndex,
				baseNameCount,
				tocDir,
				entries[i].SpineIndex,
			)
		}
	}
}

func (r *Reader) resolvePath(href string) string {
	if r.opfDir == "" {
		return href
	}
	return r.opfDir + "/" + href
}

// ResolveLink maps an href found in chapter `from` (e.g. "../Text/ch5.xhtml#n3")
// to the spine index it points to and its fragment. An empty file part refers
// to the chapter itself. ok is false when the target is not a spine document.
func (r *Reader) ResolveLink(from int, href string) (spineIndex int, fragment string, ok bool) {
	if from < 0 || from >= len(r.spine) {
		return 0, "", false
	}
	file := href
	if i := strings.IndexByte(href, '#'); i != -1 {
		file, fragment = href[:i], href[i+1:]
	}
	if dec, err := url.PathUnescape(fragment); err == nil {
		fragment = dec
	}
	if file == "" {
		return from, fragment, true
	}
	if dec, err := url.PathUnescape(file); err == nil {
		file = dec
	}
	if q := strings.IndexByte(file, '?'); q != -1 {
		file = file[:q]
	}

	norm := func(p string) string {
		return strings.ToLower(path.Clean(strings.ReplaceAll(p, "\\", "/")))
	}
	base := path.Dir(r.resolvePath(r.spine[from].Href))
	target := norm(path.Join(base, file))
	for i, item := range r.spine {
		full := r.resolvePath(item.Href)
		if dec, err := url.PathUnescape(full); err == nil {
			full = dec
		}
		if norm(full) == target {
			return i, fragment, true
		}
	}
	return 0, "", false
}

var noteBlockTags = map[string]bool{"li": true, "p": true, "div": true, "dd": true, "aside": true, "section": true, "blockquote": true, "td": true}
var noteMarkerRegex = regexp.MustCompile(`^\s*[\[\(]?\d{1,4}[\]\)\.:]?\s*`)

const maxPreviewRunes = 1200

// LinkPreview returns the plain text of the block a link points at (e.g. an
// endnote in another file), for showing in a popover without leaving the page.
func (r *Reader) LinkPreview(from int, href string) (string, bool) {
	idx, frag, ok := r.ResolveLink(from, href)
	if !ok || frag == "" {
		return "", false
	}
	data, err := r.readFile(r.resolvePath(r.spine[idx].Href))
	if err != nil {
		return "", false
	}
	doc, err := nethtml.Parse(strings.NewReader(string(data)))
	if err != nil {
		return "", false
	}

	attr := func(n *nethtml.Node, key string) string {
		for _, a := range n.Attr {
			if a.Key == key {
				return a.Val
			}
		}
		return ""
	}
	var target *nethtml.Node
	var find func(*nethtml.Node)
	find = func(n *nethtml.Node) {
		if target != nil {
			return
		}
		if n.Type == nethtml.ElementNode && (attr(n, "id") == frag || (n.Data == "a" && attr(n, "name") == frag)) {
			target = n
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			find(c)
		}
	}
	find(doc)
	if target == nil {
		return "", false
	}

	block := target
	for block != nil && !(block.Type == nethtml.ElementNode && noteBlockTags[block.Data]) {
		block = block.Parent
	}
	if block == nil {
		block = target
	}

	var sb strings.Builder
	var collect func(*nethtml.Node)
	collect = func(n *nethtml.Node) {
		switch {
		case n.Type == nethtml.TextNode:
			sb.WriteString(n.Data)
		case n.Type == nethtml.ElementNode && (n.Data == "script" || n.Data == "style"):
			return
		case n.Type == nethtml.ElementNode && n.Data == "a":
			// Skip backlinks such as "↩" or "^" that lead back to the reference
			if t := strings.TrimSpace(nodeText(n)); len([]rune(t)) <= 3 && !noteMarkerRegex.MatchString(t) {
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collect(c)
		}
		if n.Type == nethtml.ElementNode && (n.Data == "p" || n.Data == "br" || n.Data == "li") {
			sb.WriteString("\n")
		}
	}
	collect(block)

	text := strings.Join(strings.Fields(strings.ReplaceAll(sb.String(), "\n", " \u00b6 ")), " ")
	text = strings.TrimSpace(strings.Trim(strings.TrimSpace(noteMarkerRegex.ReplaceAllString(text, "")), "\u00b6 "))
	text = strings.ReplaceAll(text, " \u00b6 ", "\n\n")
	if runes := []rune(text); len(runes) > maxPreviewRunes {
		text = string(runes[:maxPreviewRunes]) + "…"
	}
	return text, text != ""
}

func nodeText(n *nethtml.Node) string {
	var sb strings.Builder
	var walk func(*nethtml.Node)
	walk = func(x *nethtml.Node) {
		if x.Type == nethtml.TextNode {
			sb.WriteString(x.Data)
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return sb.String()
}

func (r *Reader) readFile(name string) ([]byte, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Clean(name)

	f, ok := r.files[strings.ToLower(name)]
	if !ok {
		// hrefs in the OPF are URL-encoded ("Chapter%201.xhtml"); zip names are not
		if dec, err := url.PathUnescape(name); err == nil && dec != name {
			f, ok = r.files[strings.ToLower(path.Clean(dec))]
		}
	}
	if !ok {
		return nil, fmt.Errorf("file %q not found in epub", name)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// SetResourceBase makes chapter images reference base+<zip path> instead of
// being inlined as base64, which avoids holding several copies of every image.
func (r *Reader) SetResourceBase(base string) { r.resourceBase = base }

var imageExts = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png",
	".gif": "image/gif", ".svg": "image/svg+xml", ".webp": "image/webp",
}

// ReadResource returns an image entry and its MIME type for serving over HTTP.
func (r *Reader) ReadResource(name string) ([]byte, string, error) {
	mime, ok := imageExts[strings.ToLower(path.Ext(name))]
	if !ok {
		return nil, "", fmt.Errorf("not an image resource: %q", name)
	}
	data, err := r.readFile(name)
	return data, mime, err
}

// resourceRef returns the value to put in an attribute for the zip entry
// `resolved`, or "" when the entry does not exist.
func (r *Reader) resourceRef(resolved string) string {
	if r.resourceBase != "" {
		if _, ok := imageExts[strings.ToLower(path.Ext(resolved))]; ok {
			if _, found := r.files[strings.ToLower(path.Clean(resolved))]; found {
				u := url.URL{Path: strings.TrimPrefix(path.Clean(resolved), "/")}
				return r.resourceBase + u.EscapedPath()
			}
			return ""
		}
	}
	return r.fileToDataURI(resolved)
}

func (r *Reader) fileToDataURI(filePath string) string {
	data, err := r.readFile(filePath)
	if err != nil {
		return ""
	}
	mimeType := http.DetectContentType(data)
	ext := strings.ToLower(path.Ext(filePath))
	switch ext {
	case ".jpg", ".jpeg":
		mimeType = "image/jpeg"
	case ".png":
		mimeType = "image/png"
	case ".gif":
		mimeType = "image/gif"
	case ".svg":
		mimeType = "image/svg+xml"
	case ".webp":
		mimeType = "image/webp"
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

var resourceAttrRegex = regexp.MustCompile(`(?i)((?:^|[\s:])(?:src|href)=)(?:"([^"]*)"|'([^']*)')`)

// markupExts are navigation targets, not resources: inlining them as data URIs
// would base64 an entire chapter into a link.
var markupExts = map[string]bool{".xhtml": true, ".html": true, ".htm": true, ".xml": true, ".ncx": true, ".opf": true}

func (r *Reader) rewriteResources(html string, chapterDir string) string {
	cache := make(map[string]string)
	return resourceAttrRegex.ReplaceAllStringFunc(html, func(m string) string {
		sub := resourceAttrRegex.FindStringSubmatch(m)
		quote, value := `"`, sub[2]
		if strings.HasPrefix(m[len(sub[1]):], "'") {
			quote, value = "'", sub[3]
		}
		if value == "" || strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") ||
			strings.HasPrefix(value, "data:") || strings.HasPrefix(value, "#") ||
			strings.HasPrefix(value, "mailto:") {
			return m
		}
		if markupExts[strings.ToLower(path.Ext(value))] {
			return m
		}
		uri, ok := cache[value]
		if !ok {
			resolved := path.Clean(chapterDir + "/" + value)
			uri = r.resourceRef(resolved)
			if uri == "" {
				if dec, err := url.PathUnescape(value); err == nil && dec != value {
					uri = r.resourceRef(path.Clean(chapterDir + "/" + dec))
				}
			}
			cache[value] = uri
		}
		if uri == "" {
			return m
		}
		return sub[1] + quote + uri + quote
	})
}

func extractAttr(s string, attr string) string {
	search := attr + `="`
	idx := strings.Index(s, search)
	if idx == -1 {
		search = attr + `='`
		idx = strings.Index(s, search)
		if idx == -1 {
			return ""
		}
	}
	s = s[idx+len(search):]
	end := strings.IndexByte(s, search[len(search)-1])
	if end == -1 {
		return ""
	}
	return s[:end]
}

func extractTextContent(s string) string {
	start := strings.IndexByte(s, '>')
	if start == -1 {
		return ""
	}
	s = s[start+1:]
	end := strings.Index(s, "</")
	if end == -1 {
		end = strings.Index(s, "<")
		if end == -1 {
			return s
		}
	}
	return strings.TrimSpace(s[:end])
}

func (r *Reader) ensureWordCounts() {
	r.wordMu.Lock()
	defer r.wordMu.Unlock()
	if len(r.chapterWords) == len(r.spine) {
		return
	}
	r.chapterWords = make([]int, len(r.spine))
	for i, item := range r.spine {
		fullPath := r.resolvePath(item.Href)
		data, err := r.readFile(fullPath)
		if err != nil {
			continue
		}
		plainText := stripHTML(string(data))
		r.chapterWords[i] = len(strings.Fields(plainText))
	}
}

func (r *Reader) ChapterWordCount(spineIndex int) int {
	if spineIndex < 0 || spineIndex >= len(r.spine) {
		return 0
	}
	r.ensureWordCounts()
	return r.chapterWords[spineIndex]
}

func (r *Reader) ReadingStats(spineIndex int) (totalWords int, remainingWords int, chapterWords int) {
	r.ensureWordCounts()
	if spineIndex < 0 {
		spineIndex = 0
	}
	for i, w := range r.chapterWords {
		totalWords += w
		if i >= spineIndex {
			remainingWords += w
		}
	}
	if spineIndex < len(r.chapterWords) {
		chapterWords = r.chapterWords[spineIndex]
	}
	return totalWords, remainingWords, chapterWords
}

func (r *Reader) Search(query string) []SearchResult {
	query = strings.TrimSpace(query)
	if query == "" {
		return []SearchResult{}
	}

	lowerQuery := strings.ToLower(query)
	origQuery := query
	var results []SearchResult

	for idx, item := range r.spine {
		fullPath := r.resolvePath(item.Href)
		data, err := r.readFile(fullPath)
		if err != nil {
			continue
		}

		plainText := stripHTML(string(data))
		lowerText := strings.ToLower(plainText)
		if len(lowerText) != len(plainText) {
			// Lowercasing changed byte lengths (e.g. "İ"), so offsets would not line up
			lowerText = plainText
			lowerQuery = origQuery
		}

		pos := 0
		matchCount := 0
		var firstSnippet string

		for {
			matchIdx := strings.Index(lowerText[pos:], lowerQuery)
			if matchIdx == -1 {
				break
			}
			absIdx := pos + matchIdx
			matchCount++

			if firstSnippet == "" {
				start := absIdx - 40
				if start < 0 {
					start = 0
				}
				for start > 0 && !utf8.RuneStart(plainText[start]) {
					start--
				}
				end := absIdx + len(lowerQuery) + 40
				if end > len(plainText) {
					end = len(plainText)
				}
				for end < len(plainText) && !utf8.RuneStart(plainText[end]) {
					end++
				}
				snippet := plainText[start:end]
				if start > 0 {
					snippet = "…" + snippet
				}
				if end < len(plainText) {
					snippet = snippet + "…"
				}
				firstSnippet = snippet
			}

			pos = absIdx + len(lowerQuery)
			if pos >= len(lowerText) {
				break
			}
		}

		if matchCount > 0 {
			chTitle := r.getChapterTitle(idx)
			results = append(results, SearchResult{
				SpineIndex:   idx,
				ChapterTitle: chTitle,
				Snippet:      firstSnippet,
				MatchCount:   matchCount,
			})
		}
	}

	if results == nil {
		results = []SearchResult{}
	}
	return results
}

func (r *Reader) getChapterTitle(spineIndex int) string {
	var findInTOC func(entries []TOCEntry) string
	findInTOC = func(entries []TOCEntry) string {
		for _, e := range entries {
			if e.SpineIndex == spineIndex && e.Title != "" {
				return e.Title
			}
			if len(e.Children) > 0 {
				if t := findInTOC(e.Children); t != "" {
					return t
				}
			}
		}
		return ""
	}

	if t := findInTOC(r.toc); t != "" {
		return t
	}
	return fmt.Sprintf("Chapter %d", spineIndex+1)
}

// insertIntoTOC places newEntry right after the entry that precedes it in the
// book (the one with the highest spine index below it), as that entry's sibling.
// Nesting it under the previous entry instead made every added chapter a child of
// the one before, producing an ever-deeper staircase. It reports false when there
// is no preceding entry.
func insertIntoTOC(entries []TOCEntry, newEntry TOCEntry) ([]TOCEntry, bool) {
	type loc struct {
		list  *[]TOCEntry
		idx   int
		spine int
	}
	var best *loc
	var find func(list *[]TOCEntry)
	find = func(list *[]TOCEntry) {
		for i := range *list {
			e := &(*list)[i]
			if e.SpineIndex < newEntry.SpineIndex && (best == nil || e.SpineIndex >= best.spine) {
				best = &loc{list, i, e.SpineIndex}
			}
			find(&e.Children)
		}
	}
	find(&entries)
	if best == nil {
		return entries, false
	}
	l := *best.list
	l = append(l, TOCEntry{})
	copy(l[best.idx+2:], l[best.idx+1:])
	l[best.idx+1] = newEntry
	*best.list = l
	return entries, true
}

var (
	headingOpenRegex = regexp.MustCompile(`(?i)<h([1-6])\b([^>]*)>`)
	headingFullRegex = regexp.MustCompile(`(?is)<h([1-6])\b([^>]*)>(.*?)</h[1-6]>`)
	idAttrRegex      = regexp.MustCompile(`(?i)\bid\s*=\s*(?:"([^"]*)"|'([^']*)')`)
)

// addHeadingIDs gives every heading an id (reader-h-N, N = its position in the
// file) so headings can be linked from the TOC even when the book left them
// unmarked. It must give the same result when the TOC is built and when the
// chapter is served.
func addHeadingIDs(html string) string {
	n := -1
	return headingOpenRegex.ReplaceAllStringFunc(html, func(tag string) string {
		n++
		m := headingOpenRegex.FindStringSubmatch(tag)
		if idAttrRegex.MatchString(m[2]) {
			return tag
		}
		return fmt.Sprintf(`<h%s id="reader-h-%d"%s>`, m[1], n, m[2])
	})
}

type fileHeading struct{ title, id string }

// fileHeadings lists the headings of a chapter that are usable as TOC entries.
func fileHeadings(html string) []fileHeading {
	var out []fileHeading
	seen := map[string]bool{}
	for _, m := range headingFullRegex.FindAllStringSubmatch(addHeadingIDs(html), -1) {
		title := strings.Join(strings.Fields(stripHTML(m[3])), " ")
		if title == "" || len(title) >= 80 || seen[strings.ToLower(title)] {
			continue
		}
		idm := idAttrRegex.FindStringSubmatch(m[2])
		id := ""
		if idm != nil {
			id = idm[1]
			if id == "" {
				id = idm[2]
			}
		}
		if id == "" {
			continue
		}
		seen[strings.ToLower(title)] = true
		out = append(out, fileHeading{title, id})
	}
	return out
}

// entryForSpine finds the TOC entry that points at the start of spine item i.
func entryForSpine(entries []TOCEntry, i int) *TOCEntry {
	for k := range entries {
		if entries[k].SpineIndex == i {
			return &entries[k]
		}
		if e := entryForSpine(entries[k].Children, i); e != nil {
			return e
		}
	}
	return nil
}

// maxHeadingsPerFile bounds how many entries one file can add, so a heading-rich
// file does not flood the sidebar.
const maxHeadingsPerFile = 20

// augmentTOCWithHeadings adds entries for chapters the book's own TOC misses. For
// every spine file the TOC does not point at, its headings become entries: the
// first heading opens the file's entry and the rest nest beneath it, so chapters
// that share a file are still reachable.
func (r *Reader) augmentTOCWithHeadings() {
	covered := make(map[int]bool)
	var walk func([]TOCEntry)
	walk = func(entries []TOCEntry) {
		for _, e := range entries {
			covered[e.SpineIndex] = true
			walk(e.Children)
		}
	}
	walk(r.toc)

	for i, item := range r.spine {
		if covered[i] {
			continue
		}

		fullPath := r.resolvePath(item.Href)
		data, err := r.readFile(fullPath)
		if err != nil {
			continue
		}

		heads := fileHeadings(string(data))
		if len(heads) == 0 {
			continue
		}
		if len(heads) > maxHeadingsPerFile {
			heads = heads[:maxHeadingsPerFile]
		}

		// The book's TOC often points at a stub page just before the content with
		// the same title; nest under that entry instead of repeating it.
		parent := entryForSpine(r.toc, i-1)
		if parent != nil && strings.EqualFold(parent.Title, heads[0].title) {
			heads = heads[1:]
		} else {
			parent = nil
		}

		var children []TOCEntry
		if parent == nil {
			main := TOCEntry{Title: heads[0].title, Href: item.Href, SpineIndex: i}
			for _, h := range heads[1:] {
				main.Children = append(main.Children, TOCEntry{Title: h.title, Href: item.Href + "#" + h.id, SpineIndex: i})
			}
			if updated, inserted := insertIntoTOC(r.toc, main); inserted {
				r.toc = updated
			} else {
				r.toc = append([]TOCEntry{main}, r.toc...)
			}
		} else {
			for _, h := range heads {
				children = append(children, TOCEntry{Title: h.title, Href: item.Href + "#" + h.id, SpineIndex: i})
			}
			parent.Children = append(parent.Children, children...)
		}
		covered[i] = true
	}
}

func stripHTML(s string) string {
	if s == "" {
		return ""
	}
	// XHTML allows self-closing tags like <title />. The HTML tokenizer treats
	// <title> as a raw-text element, so without normalizing it the rest of the
	// document is swallowed as title text and the word count becomes zero.
	s = fixSelfClosingTags(s)
	var b strings.Builder
	z := nethtml.NewTokenizer(strings.NewReader(s))
	skipDepth := 0

	for {
		tt := z.Next()
		switch tt {
		case nethtml.ErrorToken:
			return strings.Join(strings.Fields(b.String()), " ")
		case nethtml.StartTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if tag == "head" || tag == "style" || tag == "script" || tag == "svg" || tag == "xml" {
				skipDepth++
			}
		case nethtml.EndTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if (tag == "head" || tag == "style" || tag == "script" || tag == "svg" || tag == "xml") && skipDepth > 0 {
				skipDepth--
			}
		case nethtml.TextToken:
			if skipDepth == 0 {
				b.Write(z.Text())
				b.WriteByte(' ')
			}
		case nethtml.CommentToken, nethtml.DoctypeToken:
			// ignore HTML comments and doctypes
		}
	}
}
