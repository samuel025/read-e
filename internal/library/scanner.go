package library

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"epub-reader/internal/epub"
)

var pdfPageRegex = regexp.MustCompile(`(?i)/Type\s*/Page\b`)
var pdfCountRegex = regexp.MustCompile(`/Count\s+(\d+)`)

func CountPDFPages(filePath string) int {
	f, err := os.Open(filePath)
	if err != nil {
		return 0
	}
	defer f.Close()

	buf := make([]byte, 128*1024)
	var overlap []byte
	count := 0
	maxCountHeader := 0

	for {
		n, err := f.Read(buf)
		if n > 0 {
			chunk := append(overlap, buf[:n]...)
			// A match lying wholly inside the carried-over tail was already counted
			for _, loc := range pdfPageRegex.FindAllIndex(chunk, -1) {
				if loc[1] > len(overlap) {
					count++
				}
			}

			if maxCountHeader == 0 {
				cMatches := pdfCountRegex.FindAllSubmatch(chunk, -1)
				for _, cm := range cMatches {
					if len(cm) > 1 {
						var val int
						if _, scanErr := fmt.Sscanf(string(cm[1]), "%d", &val); scanErr == nil && val > maxCountHeader {
							maxCountHeader = val
						}
					}
				}
			}

			if len(chunk) > 64 {
				overlap = make([]byte, 64)
				copy(overlap, chunk[len(chunk)-64:])
			} else {
				overlap = nil
			}
		}
		if err != nil {
			break
		}
	}

	if count > 0 {
		return count
	}
	return maxCountHeader
}

func ScanFolder(folderPath string) ([]BookMeta, error) {
	var paths []string
	err := filepath.Walk(folderPath, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if ext := strings.ToLower(filepath.Ext(info.Name())); ext == ".epub" || ext == ".pdf" {
			paths = append(paths, p)
		}
		return nil
	})

	// Parsing a book (zip, OPF, cover) is independent work, so do it in parallel
	metas := make([]BookMeta, len(paths))
	ok := make([]bool, len(paths))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, p := range paths {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, p string) {
			defer wg.Done()
			defer func() { <-sem }()
			meta, parseErr := extractMeta(p)
			if parseErr != nil {
				fmt.Fprintf(os.Stderr, "warning: skipping %s: %v\n", p, parseErr)
				return
			}
			metas[i], ok[i] = meta, true
		}(i, p)
	}
	wg.Wait()

	var books []BookMeta
	for i := range metas {
		if ok[i] {
			books = append(books, metas[i])
		}
	}
	return books, err
}

func ScanFile(filePath string) (BookMeta, error) {
	return extractMeta(filePath)
}

func extractMeta(filePath string) (BookMeta, error) {
	absPath, _ := filepath.Abs(filePath)
	hash := sha256.Sum256([]byte(absPath))
	id := fmt.Sprintf("%x", hash[:8])
	ext := strings.ToLower(filepath.Ext(filePath))

	if ext == ".pdf" {
		title := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
		totalCount := CountPDFPages(absPath)
		return BookMeta{
			ID:          id,
			Title:       title,
			Author:      "",
			FilePath:    absPath,
			CoverBase64: "",
			Format:      "pdf",
			TotalCount:  totalCount,
			AddedAt:     time.Now(),
		}, nil
	}

	reader, err := epub.Open(filePath)
	if err != nil {
		return BookMeta{}, err
	}
	defer reader.Close()

	info := reader.Info()

	title := info.Title
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	}

	return BookMeta{
		ID:          id,
		Title:       title,
		Author:      info.Author,
		FilePath:    absPath,
		CoverBase64: info.CoverBase64,
		Format:      "epub",
		TotalCount:  info.SpineCount,
		AddedAt:     time.Now(),
	}, nil
}
