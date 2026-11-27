package secretscan

import (
	"bytes"
	"errors"
	"io"
	"os"
	"regexp"
	"sort"

	"piso/internal/patterns"
)

// PatternFinding contains locations only, never matched bytes or samples.
// Column is a one-based byte column, also for binary and non-UTF-8 files.
type PatternFinding struct {
	Path      string
	Line      int
	Column    int
	PatternID string
}

var placeholder = regexp.MustCompile(`piso_[A-Za-z0-9_.-]{6,}\b`)

// ScanPatterns checks only files selected by the default filename library.
// Selected hidden, ignored, dependency and binary files are included.
// Files are read one at a time in full: arbitrary
// user-supplied regexes can span lines or exceed any fixed streaming overlap.
// Memory usage therefore scales with the largest file and its match count.
func ScanPatterns(root string, library *patterns.Compiled) ([]PatternFinding, error) {
	filenames, err := LoadFilenames("")
	if err != nil {
		return nil, err
	}
	return ScanPatternsWithFilenames(root, library, filenames)
}

// ScanPatternsWithFilenames applies filename selection before opening files.
func ScanPatternsWithFilenames(root string, library *patterns.Compiled, filenames *Filenames) ([]PatternFinding, error) {
	var findings []PatternFinding
	_, err := scanSelectedTree(root, filenames.Match, func(path, rel string) (bool, error) {
		data, err := readPatternFile(path)
		if err != nil {
			return false, err
		}
		type hit struct {
			id    string
			start int
		}
		var hits []hit
		library.VisitMatches(data, func(entry patterns.Entry, start, end int) {
			// Match the gateway's treatment of placeholder-bearing hits.
			if placeholder.Match(data[start:end]) {
				return
			}
			hits = append(hits, hit{entry.ID, start})
		})
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].start < hits[j].start })
		line, lineStart, pos := 1, 0, 0
		for _, h := range hits {
			for pos < h.start {
				if data[pos] == '\n' {
					line++
					lineStart = pos + 1
				}
				pos++
			}
			findings = append(findings, PatternFinding{Path: rel, Line: line, Column: h.start - lineStart + 1, PatternID: h.id})
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return findings, nil
}

func readPatternFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open file")
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("cannot inspect regular file")
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, f); err != nil {
		return nil, errors.New("cannot read file")
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != int64(buf.Len()) || after.Size() != int64(buf.Len()) || !before.ModTime().Equal(after.ModTime()) {
		return nil, errors.New("file changed during workspace check; retry")
	}
	return buf.Bytes(), nil
}
