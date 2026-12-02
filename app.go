package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"

	"epub-reader/internal/epub"
	"epub-reader/internal/library"
	"epub-reader/internal/store"

	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

type App struct {
	ctx   context.Context
	store *store.Store

	mu        sync.Mutex
	openBooks map[string]*epub.Reader
	bookPaths map[string]string

	// pendingOpen is a book the app was launched with (file manager / command
	// line); the frontend collects it once it is ready.
	pendingOpen string

	// Read aloud (see speech.go)
	speechMu   sync.Mutex
	speechCmds []*exec.Cmd
	speechGen  int
	speechNext *prefetched
}

func NewApp() *App {
	return &App{
		openBooks: make(map[string]*epub.Reader),
		bookPaths: make(map[string]string),
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx

	configDir, err := os.UserConfigDir()
	if err != nil {
		configDir = os.TempDir()
	}
	dbPath := filepath.Join(configDir, "read-e", "library.db")

	s, err := store.New(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to open store: %v\n", err)
		return
	}
	a.store = s

	books, _ := s.GetBooks()
	for _, b := range books {
		a.bookPaths[b.ID] = b.FilePath
	}

	if id := a.openFromArgs(os.Args[1:]); id != "" {
		a.mu.Lock()
		a.pendingOpen = id
		a.mu.Unlock()
	}
}

// pathFromArg turns a launch argument (plain path or file:// URI, as passed by
// desktop entries using %U) into a supported book path, or "" if it is not one.
func pathFromArg(arg string) string {
	if strings.HasPrefix(arg, "file://") {
		u, err := url.Parse(arg)
		if err != nil {
			return ""
		}
		arg = u.Path
	}
	switch strings.ToLower(filepath.Ext(arg)) {
	case ".epub", ".pdf":
		if st, err := os.Stat(arg); err == nil && !st.IsDir() {
			return arg
		}
	}
	return ""
}

// addPath registers a book file in the library (if new) and returns its id.
func (a *App) addPath(path string) (string, error) {
	meta, err := library.ScanFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to parse %s: %w", path, err)
	}
	// Re-adding a known book must not reset it (its cover may have been generated later)
	if _, err := a.store.GetBook(meta.ID); err != nil {
		if err := a.store.UpsertBook(meta); err != nil {
			return "", err
		}
	}
	a.mu.Lock()
	a.bookPaths[meta.ID] = meta.FilePath
	a.mu.Unlock()
	return meta.ID, nil
}

// openFromArgs adds the first supported book among args and returns its id.
func (a *App) openFromArgs(args []string) string {
	for _, arg := range args {
		if p := pathFromArg(arg); p != "" {
			id, err := a.addPath(p)
			if err != nil {
				fmt.Fprintf(os.Stderr, "open %s: %v\n", p, err)
				continue
			}
			return id
		}
	}
	return ""
}

// onSecondInstance runs when the app is launched again (e.g. double-clicking
// another book); it opens the book in the existing window.
func (a *App) onSecondInstance(data options.SecondInstanceData) {
	runtime.WindowUnminimise(a.ctx)
	runtime.WindowShow(a.ctx)
	if id := a.openFromArgs(data.Args); id != "" {
		runtime.EventsEmit(a.ctx, "open-book", id)
	}
}

// GetPendingOpen returns (once) the book id the app was launched with.
func (a *App) GetPendingOpen() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := a.pendingOpen
	a.pendingOpen = ""
	return id
}

// AddBooks adds several files (e.g. dropped onto the window) and returns the library.
func (a *App) AddBooks(paths []string) ([]library.BookMeta, error) {
	added := 0
	var firstErr error
	for _, p := range paths {
		path := pathFromArg(p)
		if path == "" {
			continue
		}
		if _, err := a.addPath(path); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		added++
	}
	if added == 0 && firstErr != nil {
		return nil, firstErr
	}
	return a.store.GetBooks()
}

func (a *App) shutdown(ctx context.Context) {
	a.StopSpeaking()
	a.mu.Lock()
	for _, r := range a.openBooks {
		r.Close()
	}
	a.mu.Unlock()

	if a.store != nil {
		a.store.Close()
	}
}

func (a *App) ScanLibrary(folderPath string) ([]library.BookMeta, error) {
	books, err := library.ScanFolder(folderPath)
	if err != nil {
		return nil, err
	}

	for _, b := range books {
		if err := a.store.UpsertBook(b); err != nil {
			fmt.Fprintf(os.Stderr, "failed to save book %s: %v\n", b.Title, err)
		}
		a.mu.Lock()
		a.bookPaths[b.ID] = b.FilePath
		a.mu.Unlock()
	}

	return a.store.GetBooks()
}

func (a *App) AddBook(filePath string) ([]library.BookMeta, error) {
	meta, err := library.ScanFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", filePath, err)
	}

	if err := a.store.UpsertBook(meta); err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.bookPaths[meta.ID] = meta.FilePath
	a.mu.Unlock()

	return a.store.GetBooks()
}

func (a *App) GetLibrary() ([]library.BookMeta, error) {
	return a.store.GetBooks()
}

func (a *App) UpdateBookCover(bookID string, coverBase64 string) error {
	return a.store.UpdateBookCover(bookID, coverBase64)
}

func (a *App) UpdateBookTotalCount(bookID string, totalCount int) error {
	return a.store.UpdateBookTotalCount(bookID, totalCount)
}

func (a *App) LogReadingSession(date string, durationSecs int, pagesTurned int) error {
	return a.store.LogReadingSession(date, durationSecs, pagesTurned)
}

func (a *App) MarkBookFinished(bookID string, finished bool) error {
	return a.store.MarkBookFinished(bookID, finished)
}

func (a *App) GetReadingInsights() (store.ReadingInsights, error) {
	return a.store.GetReadingInsights()
}

func (a *App) RemoveBook(bookID string) error {
	a.mu.Lock()
	if r, ok := a.openBooks[bookID]; ok {
		r.Close()
	}
	delete(a.openBooks, bookID)
	delete(a.bookPaths, bookID)
	a.mu.Unlock()
	return a.store.RemoveBook(bookID)
}

func (a *App) CreateShelf(name, description, color string) (store.Shelf, error) {
	return a.store.CreateShelf(name, description, color)
}

func (a *App) GetShelves() ([]store.Shelf, error) {
	return a.store.GetShelves()
}

func (a *App) GetShelf(shelfID string) (store.Shelf, error) {
	return a.store.GetShelf(shelfID)
}

func (a *App) UpdateShelf(id, name, description, color string) error {
	return a.store.UpdateShelf(id, name, description, color)
}

func (a *App) DeleteShelf(id string) error {
	return a.store.DeleteShelf(id)
}

func (a *App) AddBookToShelf(shelfID, bookID string) error {
	return a.store.AddBookToShelf(shelfID, bookID)
}

func (a *App) RemoveBookFromShelf(shelfID, bookID string) error {
	return a.store.RemoveBookFromShelf(shelfID, bookID)
}

func (a *App) GetShelfBookIDs(shelfID string) ([]string, error) {
	return a.store.GetShelfBookIDs(shelfID)
}

func (a *App) GetBookShelfIDs(bookID string) ([]string, error) {
	return a.store.GetBookShelfIDs(bookID)
}

func (a *App) SetBookShelves(bookID string, shelfIDs []string) error {
	return a.store.SetBookShelves(bookID, shelfIDs)
}

func (a *App) OpenBook(bookID string) (epub.BookInfo, error) {
	meta, metaErr := a.store.GetBook(bookID)
	if metaErr == nil && meta.Format == "pdf" {
		totalCount := meta.TotalCount
		if totalCount <= 0 {
			totalCount = library.CountPDFPages(meta.FilePath)
			if totalCount > 0 {
				_ = a.store.UpdateBookTotalCount(bookID, totalCount)
			}
		}
		return epub.BookInfo{
			Title:      meta.Title,
			Author:     meta.Author,
			Format:     "pdf",
			SpineCount: totalCount,
		}, nil
	}

	reader, err := a.getReader(bookID)
	if err != nil {
		return epub.BookInfo{}, err
	}
	info := reader.Summary()
	info.Format = "epub"
	if metaErr == nil && meta.TotalCount <= 0 && info.SpineCount > 0 {
		_ = a.store.UpdateBookTotalCount(bookID, info.SpineCount)
	}
	return info, nil
}

func (a *App) GetTOC(bookID string) ([]epub.TOCEntry, error) {
	reader, err := a.getReader(bookID)
	if err != nil {
		return nil, err
	}
	toc := reader.TOC()
	if toc == nil {
		toc = []epub.TOCEntry{}
	}
	return toc, nil
}

func (a *App) GetChapter(bookID string, spineIndex int) (string, error) {
	reader, err := a.getReader(bookID)
	if err != nil {
		return "", err
	}
	return reader.ChapterHTML(spineIndex)
}

// LinkTarget is where an in-book link points.
type LinkTarget struct {
	Found      bool   `json:"found"`
	SpineIndex int    `json:"spineIndex"`
	Hash       string `json:"hash"`
}

// ResolveLink resolves an href clicked in chapter spineIndex to a spine position.
func (a *App) ResolveLink(bookID string, spineIndex int, href string) (LinkTarget, error) {
	reader, err := a.getReader(bookID)
	if err != nil {
		return LinkTarget{}, err
	}
	idx, hash, ok := reader.ResolveLink(spineIndex, href)
	return LinkTarget{Found: ok, SpineIndex: idx, Hash: hash}, nil
}

// GetLinkPreview returns the text a link in chapter spineIndex points at, so
// notes in another file can be previewed in place.
func (a *App) GetLinkPreview(bookID string, spineIndex int, href string) (string, error) {
	reader, err := a.getReader(bookID)
	if err != nil {
		return "", err
	}
	text, _ := reader.LinkPreview(spineIndex, href)
	return text, nil
}

func (a *App) SaveProgress(bookID string, spineIndex int, scrollOffset float64) error {
	return a.store.SaveProgress(epub.ReadingPosition{
		BookID:       bookID,
		SpineIndex:   spineIndex,
		ScrollOffset: scrollOffset,
	})
}

func (a *App) GetProgress(bookID string) (epub.ReadingPosition, error) {
	return a.store.GetProgress(bookID)
}

func (a *App) AddHighlight(h epub.Highlight) error {
	return a.store.SaveHighlight(h)
}

func (a *App) GetHighlights(bookID string) ([]epub.Highlight, error) {
	return a.store.GetHighlights(bookID)
}

func (a *App) DeleteHighlight(id string) error {
	return a.store.DeleteHighlight(id)
}

func (a *App) UpdateHighlightNote(id string, note string) error {
	return a.store.UpdateHighlightNote(id, note)
}

func (a *App) SaveBookmark(b epub.Bookmark) error {
	return a.store.SaveBookmark(b)
}

func (a *App) GetBookmarks(bookID string) ([]epub.Bookmark, error) {
	return a.store.GetBookmarks(bookID)
}

func (a *App) DeleteBookmark(id string) error {
	return a.store.DeleteBookmark(id)
}

func (a *App) SearchBook(bookID string, query string) ([]epub.SearchResult, error) {
	reader, err := a.getReader(bookID)
	if err != nil {
		return nil, err
	}
	return reader.Search(query), nil
}

func (a *App) GetChapterWordCount(bookID string, spineIndex int) (int, error) {
	reader, err := a.getReader(bookID)
	if err != nil {
		return 0, err
	}
	return reader.ChapterWordCount(spineIndex), nil
}

func (a *App) GetReadingStats(bookID string, spineIndex int) (epub.BookReadingStats, error) {
	reader, err := a.getReader(bookID)
	if err != nil {
		return epub.BookReadingStats{}, err
	}
	totalWords, remWords, chapWords := reader.ReadingStats(spineIndex)
	bookMins := int(math.Round(float64(remWords) / 220.0))
	chapMins := int(math.Round(float64(chapWords) / 220.0))
	if chapMins == 0 && chapWords > 0 {
		chapMins = 1
	}
	return epub.BookReadingStats{
		TotalWords:      totalWords,
		RemainingWords:  remWords,
		ChapterWords:    chapWords,
		BookMinutesLeft: bookMins,
		ChapterMinutes:  chapMins,
	}, nil
}

func (a *App) SaveSettings(settings epub.AppSettings) error {
	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return a.store.SaveSetting("app_settings", string(data))
}

func (a *App) GetSettings() epub.AppSettings {
	val := a.store.GetSetting("app_settings")
	if val == "" {
		return epub.AppSettings{
			Theme:      "dark",
			FontSize:   1.0,
			FontFamily: "'Inter', system-ui, sans-serif",
			MaxWidth:   780,
			LineHeight: 1.7,
			TextAlign:  "left",
		}
	}
	var s epub.AppSettings
	json.Unmarshal([]byte(val), &s)
	if s.MaxWidth == 0 {
		s.MaxWidth = 780
	}
	if s.LineHeight == 0 {
		s.LineHeight = 1.7
	}
	if s.TextAlign == "" {
		s.TextAlign = "left"
	}
	return s
}

func (a *App) SelectFolder() (string, error) {
	dir, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Select EPUB Library Folder",
	})
	return dir, err
}

func (a *App) SelectFile() (string, error) {
	file, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Select Book File",
		Filters: []runtime.FileFilter{
			{DisplayName: "Books and Documents (*.epub, *.pdf)", Pattern: "*.epub;*.pdf"},
			{DisplayName: "EPUB Files (*.epub)", Pattern: "*.epub"},
			{DisplayName: "PDF Documents (*.pdf)", Pattern: "*.pdf"},
		},
	})
	return file, err
}

// filePathFor resolves a book's file, preferring the in-memory map over a DB query.
func (a *App) filePathFor(bookID string) string {
	a.mu.Lock()
	p, ok := a.bookPaths[bookID]
	a.mu.Unlock()
	if ok {
		return p
	}
	if meta, err := a.store.GetBook(bookID); err == nil {
		return meta.FilePath
	}
	return ""
}

func (a *App) GetPDFData(bookID string) ([]byte, error) {
	filePath := a.filePathFor(bookID)
	if filePath == "" {
		return nil, fmt.Errorf("book %q not found", bookID)
	}
	return os.ReadFile(filePath)
}

func (a *App) getReader(bookID string) (*epub.Reader, error) {
	a.mu.Lock()
	if r, ok := a.openBooks[bookID]; ok {
		a.mu.Unlock()
		return r, nil
	}
	filePath, ok := a.bookPaths[bookID]
	a.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("book %q not found", bookID)
	}

	// Opening parses the whole book; do it without holding the lock so other
	// calls (progress saves, library loads) are not blocked meanwhile.
	r, err := epub.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open book: %w", err)
	}
	r.SetResourceBase("/epub/" + url.PathEscape(bookID) + "/")

	a.mu.Lock()
	defer a.mu.Unlock()
	if existing, ok := a.openBooks[bookID]; ok {
		r.Close()
		return existing, nil
	}
	a.openBooks[bookID] = r
	return r, nil
}

// ServeHTTP enables streaming PDFs directly over HTTP range requests via Wails AssetServer
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusOK)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/cover/") {
		bookID, err := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/cover/"))
		if err == nil && a.store != nil {
			if data, mime, err := a.store.GetCover(bookID); err == nil {
				w.Header().Set("Content-Type", mime)
				w.Header().Set("Cache-Control", "private, max-age=3600")
				_, _ = w.Write(data)
				return
			}
		}
		http.NotFound(w, r)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/epub/") {
		rest := strings.TrimPrefix(r.URL.EscapedPath(), "/epub/")
		idPart, resPart, ok := strings.Cut(rest, "/")
		bookID, err1 := url.PathUnescape(idPart)
		resName, err2 := url.PathUnescape(resPart)
		if ok && err1 == nil && err2 == nil {
			if reader, err := a.getReader(bookID); err == nil {
				if data, mime, err := reader.ReadResource(resName); err == nil {
					w.Header().Set("Content-Type", mime)
					// Not cached: the page cache would keep every image of a chapter in memory.
					w.Header().Set("Cache-Control", "no-store")
					_, _ = w.Write(data)
					return
				}
			}
		}
		http.NotFound(w, r)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/pdf/") {
		// URL.Path is already decoded; decode the raw form once, like the other routes
		bookID, unescapeErr := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/pdf/"))
		if unescapeErr != nil {
			bookID = strings.TrimPrefix(r.URL.Path, "/pdf/")
		}
		if filePath := a.filePathFor(bookID); filePath != "" {
			if _, statErr := os.Stat(filePath); statErr == nil {
				w.Header().Set("Content-Type", "application/pdf")
				w.Header().Set("Accept-Ranges", "bytes")
				http.ServeFile(w, r, filePath)
				return
			}
		}
	}
	http.NotFound(w, r)
}

// ReleaseMemory closes open readers and triggers aggressive GC and OS heap trimming
func (a *App) ReleaseMemory() {
	a.mu.Lock()
	for id, r := range a.openBooks {
		r.Close()
		delete(a.openBooks, id)
	}
	a.mu.Unlock()

	debug.FreeOSMemory()
}
