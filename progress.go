package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gechr/x/human"
)

type gitCallback interface {
	Progress(p *gitProgress)
	LocalSideband(message string, term *sidebandTerminator)
	RemoteSideband(message string, term *sidebandTerminator)
}

type sidebandTerminator byte

const (
	sidebandCR sidebandTerminator = '\r'
	sidebandLF sidebandTerminator = '\n'
)

type phaseProgress struct {
	Current int
	Total   int
}

type transferStats struct {
	Bytes float64 // bytes received so far
	Speed float64 // bytes per second
}

type gitProgress struct {
	Enumerated    int
	Counted       phaseProgress
	Compressed    phaseProgress
	Objects       phaseProgress
	Deltas        phaseProgress
	Files         phaseProgress
	FilterContent phaseProgress
	Transfer      transferStats
	Transferring  bool
}

type lfsProgress struct {
	Operation    string
	CurrentFile  int
	TotalFiles   int
	CurrentBytes int64
	TotalBytes   int64
	Name         string
}

type cloneProgress struct {
	Git        gitProgress
	LFS        lfsTransfer
	noCheckout bool
}

const (
	cloneDisplayTotal = countWeight + compressWeight + receiveWeight + deltasWeight + filesWeight + checkoutWeight
	progressPercent   = 100
	countWeight       = 100
	compressWeight    = 100
	receiveWeight     = 500
	deltasWeight      = 100
	filesWeight       = 100
	checkoutWeight    = 100
	lfsReadBufferSize = 4096
	lfsPollInterval   = 100 * time.Millisecond
)

func (p *gitProgress) apply(line string) bool {
	switch {
	case strings.HasPrefix(line, "remote: Enumerating objects:"):
		return p.updateEnumerated(strings.TrimPrefix(line, "remote: Enumerating objects:"))
	case strings.HasPrefix(line, "remote: Counting objects:"):
		return p.updatePhase(
			&p.Counted,
			strings.TrimPrefix(line, "remote: Counting objects:"),
			false,
		)
	case strings.HasPrefix(line, "remote: Compressing objects:"):
		return p.updatePhase(
			&p.Compressed,
			strings.TrimPrefix(line, "remote: Compressing objects:"),
			false,
		)
	case strings.HasPrefix(line, "Receiving objects:"):
		return p.updatePhase(&p.Objects, strings.TrimPrefix(line, "Receiving objects:"), true)
	case strings.HasPrefix(line, "Resolving deltas:"):
		return p.updatePhase(&p.Deltas, strings.TrimPrefix(line, "Resolving deltas:"), false)
	case strings.HasPrefix(line, "Updating files:"):
		return p.updatePhase(&p.Files, strings.TrimPrefix(line, "Updating files:"), false)
	case strings.HasPrefix(line, "Filtering content:"):
		return p.updatePhase(
			&p.FilterContent,
			strings.TrimPrefix(line, "Filtering content:"),
			false,
		)
	default:
		return false
	}
}

func (p *gitProgress) updateEnumerated(line string) bool {
	if count, ok := readObjectCount(line); ok {
		p.Enumerated = count
	}
	p.Transferring = false
	return true
}

func (p *gitProgress) updatePhase(phase *phaseProgress, line string, trackTransfer bool) bool {
	if current, total, ok := readProgressCounts(line); ok {
		phase.Current = current
		phase.Total = total
	}
	p.Transferring = trackTransfer
	if trackTransfer {
		p.Transfer = readTransferStats(line)
	}
	return true
}

func (p *gitProgress) Current() int {
	return p.Counted.Current + p.Compressed.Current + p.Objects.Current + p.Deltas.Current + p.Files.Current + p.FilterContent.Current
}

func (p *gitProgress) Total() int {
	return p.Counted.Total + p.Compressed.Total + p.Objects.Total + p.Deltas.Total + p.Files.Total + p.FilterContent.Total
}

func (p *gitProgress) Overall() float64 {
	t := p.Total()
	if t == 0 {
		return 0
	}
	return float64(p.Current()) / float64(t)
}

func (p cloneProgress) DisplayCurrent() int {
	switch {
	case p.LFS.TotalFiles > 0:
		return countWeight +
			compressWeight +
			receiveWeight +
			deltasWeight +
			filesWeight +
			p.LFS.value(checkoutWeight)
	case p.Git.FilterContent.Total > 0:
		return countWeight +
			compressWeight +
			receiveWeight +
			deltasWeight +
			filesWeight +
			displayPhaseValue(p.Git.FilterContent, checkoutWeight)
	case p.Git.Files.Total > 0:
		return countWeight +
			compressWeight +
			receiveWeight +
			deltasWeight +
			displayPhaseValue(p.Git.Files, filesWeight)
	case p.Git.Deltas.Total > 0:
		return countWeight +
			compressWeight +
			receiveWeight +
			displayPhaseValue(p.Git.Deltas, deltasWeight)
	case p.Git.Objects.Total > 0:
		return countWeight +
			compressWeight +
			displayPhaseValue(p.Git.Objects, receiveWeight)
	case p.Git.Compressed.Total > 0:
		return countWeight + displayPhaseValue(p.Git.Compressed, compressWeight)
	case p.Git.Counted.Total > 0:
		return displayPhaseValue(p.Git.Counted, countWeight)
	default:
		return 0
	}
}

// Keep a fixed scale as Git discovers checkout and LFS work. Only the
// caller knows when follow-up commands have finished and can report 100%.
func (p cloneProgress) DisplayState(lastProgress int) (int, int) {
	total := cloneDisplayTotal
	if p.noCheckout {
		total -= filesWeight + checkoutWeight
	}
	current := max(p.DisplayCurrent(), lastProgress)
	return min(current, pendingProgressValue(total)), total
}

func (p cloneProgress) Message() string {
	switch {
	case p.LFS.TotalFiles > 0:
		switch p.LFS.Operation {
		case "download":
			return "Downloading LFS"
		default:
			return "Checking out LFS"
		}
	case p.Git.FilterContent.Total > 0:
		return "Checking out LFS"
	case p.Git.Files.Total > 0:
		return "Checking out"
	case p.Git.Deltas.Total > 0:
		return "Resolving deltas"
	case p.Git.Objects.Total > 0:
		return "Receiving objects"
	case p.Git.Compressed.Total > 0:
		return "Compressing objects"
	case p.Git.Counted.Total > 0:
		return "Counting objects"
	case p.EnumeratedObjects() > 0:
		return "Enumerating objects"
	default:
		return "Cloning"
	}
}

// EnumeratedObjects reports how many objects the remote has enumerated while
// that is still the only thing it has told us. Once any phase reports a
// denominator the bar takes over, so the count stops being worth showing.
func (p cloneProgress) EnumeratedObjects() int {
	if p.Git.Total() > 0 {
		return 0
	}
	return p.Git.Enumerated
}

func pendingProgressValue(total int) int {
	return total - max(1, total/progressPercent)
}

func displayPhaseValue(phase phaseProgress, weight int) int {
	if phase.Total <= 0 || weight <= 0 {
		return 0
	}

	current := min(max(phase.Current, 0), phase.Total)

	return current * weight / phase.Total
}

// LFS can update several files concurrently. A file number is not a
// completion count, so accumulate each file's latest byte counts.
type lfsTransfer struct {
	Operation  string
	TotalFiles int
	files      map[string]lfsBytes
	current    int64
	total      int64
}

type lfsBytes struct {
	current int64
	total   int64
}

func (l *lfsTransfer) record(p *lfsProgress) {
	if l.files == nil || l.Operation != p.Operation {
		*l = lfsTransfer{Operation: p.Operation, files: make(map[string]lfsBytes)}
	}
	l.TotalFiles = p.TotalFiles
	prev := l.files[p.Name]
	next := lfsBytes{current: min(p.CurrentBytes, p.TotalBytes), total: p.TotalBytes}
	l.files[p.Name] = next
	l.current += next.current - prev.current
	l.total += next.total - prev.total
}

func (l *lfsTransfer) value(weight int) int {
	if l.TotalFiles <= 0 || l.total <= 0 {
		return 0
	}
	// Estimate unseen files at the mean observed size until all sizes are known.
	known := float64(min(len(l.files), l.TotalFiles)) / float64(l.TotalFiles)
	return int(float64(weight) * known * float64(l.current) / float64(l.total))
}

func relayGitProgress(src io.Reader, cb gitCallback) (string, error) {
	reader := bufio.NewReader(src)
	progress := gitProgress{}
	var data bytes.Buffer

	for {
		line, term, err := readSidebandLine(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return data.String(), err
		}
		if line == "" {
			continue
		}

		if isErrorLine(line) {
			data.WriteString(line)
			remaining, _ := io.ReadAll(reader)
			if len(remaining) > 0 {
				data.WriteByte('\n')
				data.Write(remaining)
			}
			break
		}

		if progress.apply(line) {
			cb.Progress(&progress)
			continue
		}

		if message, ok := strings.CutPrefix(line, "remote: "); ok {
			cb.RemoteSideband(message, term)
		} else {
			cb.LocalSideband(line, term)
		}
	}

	return data.String(), nil
}

func relayLFSProgress(ctx context.Context, path string, fn func(*lfsProgress)) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	buffer := make([]byte, lfsReadBufferSize)
	var pending strings.Builder
	ticker := time.NewTicker(lfsPollInterval)
	defer ticker.Stop()

	for {
		n, err := file.Read(buffer)
		if n > 0 {
			pending.Write(buffer[:n])
			for {
				line, rest, ok := strings.Cut(pending.String(), "\n")
				if !ok {
					break
				}
				pending.Reset()
				pending.WriteString(rest)

				line = strings.TrimSuffix(line, "\r")
				if progress, ok := readLFSProgress(line); ok {
					fn(&progress)
				}
			}
		}

		switch {
		case err == nil:
			continue
		case errors.Is(err, io.EOF):
			select {
			case <-ctx.Done():
				if progress, ok := readLFSProgress(strings.TrimSpace(pending.String())); ok {
					fn(&progress)
				}
				return nil
			case <-ticker.C:
				continue
			}
		default:
			return err
		}
	}
}

func isErrorLine(line string) bool {
	return strings.HasPrefix(line, "error: ") || strings.HasPrefix(line, "fatal: ")
}

func readSidebandLine(reader *bufio.Reader) (string, *sidebandTerminator, error) {
	raw, err := readUntilCRLF(reader)
	if err != nil {
		return "", nil, err
	}
	line, term := trimSidebandLine(raw)
	return line, term, nil
}

func readProgressCounts(line string) (int, int, bool) {
	open := strings.IndexByte(line, '(')
	closeIdx := strings.IndexByte(line, ')')
	if open < 0 || closeIdx <= open+1 {
		return 0, 0, false
	}

	counts := line[open+1 : closeIdx]
	currentText, totalText, ok := strings.Cut(counts, "/")
	if !ok {
		return 0, 0, false
	}

	current, err := strconv.Atoi(strings.TrimSpace(currentText))
	if err != nil {
		return 0, 0, false
	}
	total, err := strconv.Atoi(strings.TrimSpace(totalText))
	if err != nil || current > total {
		return 0, 0, false
	}

	return current, total, true
}

// readObjectCount extracts the bare object count from a git progress line that
// reports no denominator. Git formats enumeration as:
//
//	"remote: Enumerating objects: 11290264, done."
func readObjectCount(line string) (int, bool) {
	value, _, _ := strings.Cut(line, ",")
	count, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || count < 0 {
		return 0, false
	}
	return count, true
}

// readTransferStats extracts transfer information after the closing paren in a
// git progress line. Git formats throughput as:
//
//	", 27.61 MiB | 13.58 MiB/s"
//
// See git/progress.c throughput_string() for the canonical format.
func readTransferStats(line string) transferStats {
	closeIdx := strings.IndexByte(line, ')')
	if closeIdx < 0 || closeIdx+1 >= len(line) {
		return transferStats{}
	}
	rest := strings.TrimLeft(line[closeIdx+1:], ", ")
	rest = strings.TrimSuffix(rest, ", done.")
	rest = strings.TrimSuffix(rest, "done.")
	rest = strings.TrimRight(rest, ", ")
	if rest == "" {
		return transferStats{}
	}

	// Split on " | " to get bytes and speed parts.
	// Format: "27.61 MiB | 13.58 MiB/s"
	bytesStr, speedStr, hasSpeed := strings.Cut(rest, " | ")

	var stats transferStats
	stats.Bytes = human.ParseByteSize(strings.TrimSpace(bytesStr))
	if hasSpeed {
		stats.Speed = human.ParseByteSize(strings.TrimSuffix(strings.TrimSpace(speedStr), "/s"))
	}
	return stats
}

func readLFSProgress(line string) (lfsProgress, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return lfsProgress{}, false
	}

	operation, rest, ok := cutProgressToken(line)
	if !ok {
		return lfsProgress{}, false
	}
	fileCounts, rest, ok := cutProgressToken(rest)
	if !ok {
		return lfsProgress{}, false
	}
	byteCounts, name, ok := cutProgressToken(rest)
	if !ok {
		return lfsProgress{}, false
	}

	currentFile, totalFiles, ok := readProgressCountsPair(fileCounts)
	if !ok {
		return lfsProgress{}, false
	}
	currentBytes, totalBytes, ok := readProgressBytesPair(byteCounts)
	if !ok {
		return lfsProgress{}, false
	}

	return lfsProgress{
		Operation:    operation,
		CurrentFile:  currentFile,
		TotalFiles:   totalFiles,
		CurrentBytes: currentBytes,
		TotalBytes:   totalBytes,
		Name:         name,
	}, true
}

func cutProgressToken(line string) (string, string, bool) {
	line = strings.TrimLeft(line, " ")
	if line == "" {
		return "", "", false
	}

	before, after, ok := strings.Cut(line, " ")
	if !ok {
		return line, "", false
	}

	return before, after, true
}

func readProgressCountsPair(value string) (int, int, bool) {
	currentText, totalText, ok := strings.Cut(value, "/")
	if !ok {
		return 0, 0, false
	}

	current, err := strconv.Atoi(currentText)
	if err != nil {
		return 0, 0, false
	}
	total, err := strconv.Atoi(totalText)
	if err != nil || total <= 0 || current <= 0 || current > total {
		return 0, 0, false
	}

	return current, total, true
}

func readProgressBytesPair(value string) (int64, int64, bool) {
	currentText, totalText, ok := strings.Cut(value, "/")
	if !ok {
		return 0, 0, false
	}

	current, err := strconv.ParseInt(currentText, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	total, err := strconv.ParseInt(totalText, 10, 64)
	if err != nil || total <= 0 || current < 0 || current > total {
		return 0, 0, false
	}

	return current, total, true
}

func readUntilCRLF(reader *bufio.Reader) (string, error) {
	var data bytes.Buffer

	for {
		b, err := reader.ReadByte()
		if err != nil {
			if err == io.EOF && data.Len() > 0 {
				return data.String(), nil
			}
			return "", err
		}

		data.WriteByte(b)
		if b == '\r' || b == '\n' {
			return data.String(), nil
		}
	}
}

func trimSidebandLine(line string) (string, *sidebandTerminator) {
	var term *sidebandTerminator
	switch {
	case strings.HasSuffix(line, "\r"):
		t := sidebandCR
		term = &t
		line = strings.TrimSuffix(line, "\r")
	case strings.HasSuffix(line, "\n"):
		t := sidebandLF
		term = &t
		line = strings.TrimSuffix(line, "\n")
	}
	return strings.TrimRight(line, " "), term
}
