package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jingkaihe/matchlock/internal/errx"
)

// logMergePollInterval matches the console follow cadence, so
// `matchlock log --source=all -f` streams at the same rate the existing follow
// support does. It is not a new operation deadline: nothing times out.
const logMergePollInterval = 100 * time.Millisecond

// mergedConsoleSource and mergedEventsSource order entries collected into the
// same batch. Console lines come first so equal timestamps resolve
// deterministically (the console record is the one written first in practice:
// the host event sink is asynchronous).
const (
	mergedConsoleSource = iota
	mergedEventsSource
)

// mergedLogLine is one output line together with the ordering metadata used to
// merge two timelines. `ts` is only populated when the line either carries a
// parseable timestamp or inherits the timestamp of the preceding line in the
// same file.
type mergedLogLine struct {
	line        string
	sourceOrder int
	seq         int
	ts          time.Time
	hasTS       bool
}

// logTail incrementally reads one log file. A missing file yields no lines and
// no error, so an absent events.jsonl is a valid (empty) timeline. A file that
// shrank (the event sink rotated it) is re-read from the start rather than
// treated as an error.
type logTail struct {
	path        string
	sourceOrder int
	offset      int64
	partial     []byte
	seq         int
	lastTS      time.Time
	hasTS       bool
}

func (t *logTail) drain() ([]mergedLogLine, error) {
	f, err := os.Open(t.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, errx.Wrap(ErrReadVMLog, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, errx.Wrap(ErrReadVMLog, err)
	}
	if info.Size() < t.offset {
		t.offset = 0
		t.partial = t.partial[:0]
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return nil, errx.Wrap(ErrReadVMLog, err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, errx.Wrap(ErrReadVMLog, err)
	}
	t.offset += int64(len(data))
	t.partial = append(t.partial, data...)
	return t.completeLines(), nil
}

func (t *logTail) completeLines() []mergedLogLine {
	var out []mergedLogLine
	for {
		idx := bytes.IndexByte(t.partial, '\n')
		if idx < 0 {
			return out
		}
		line := string(t.partial[:idx+1])
		t.partial = t.partial[idx+1:]
		out = append(out, t.entry(line))
	}
}

// flushPartial emits a trailing line that has no newline yet. It is only used
// when the stream is not following, where nothing more can be appended to it.
func (t *logTail) flushPartial() []mergedLogLine {
	if len(t.partial) == 0 {
		return nil
	}
	line := string(t.partial) + "\n"
	t.partial = t.partial[:0]
	return []mergedLogLine{t.entry(line)}
}

func (t *logTail) entry(line string) mergedLogLine {
	e := mergedLogLine{line: line, sourceOrder: t.sourceOrder, seq: t.seq}
	t.seq++
	if ts, ok := lineTimestamp(line); ok {
		e.ts, e.hasTS = ts, true
		t.lastTS, t.hasTS = ts, true
		return e
	}
	if t.hasTS {
		// An untimestamped line keeps its file position: it is ordered as if it
		// carried the timestamp of the line that preceded it.
		e.ts, e.hasTS = t.lastTS, true
	}
	return e
}

// sortMergedLines orders entries by timestamp. Untimestamped entries (lines
// that precede the first parseable timestamp in their own file, e.g. kernel
// boot output) sort first; equal keys keep the stable collection order, which
// preserves each file's own order.
func sortMergedLines(entries []mergedLogLine) {
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.hasTS != b.hasTS {
			return !a.hasTS
		}
		if !a.hasTS {
			return false
		}
		return a.ts.Before(b.ts)
	})
}

func writeMergedLines(w io.Writer, entries []mergedLogLine) error {
	for _, entry := range entries {
		if _, err := io.WriteString(w, entry.line); err != nil {
			return errx.Wrap(ErrWriteVMLog, err)
		}
	}
	return nil
}

// streamMergedLog writes the console log and the host event timeline merged by
// timestamp. Without follow the whole content of both files is ordered and
// written once; with follow each poll's new lines are ordered within that batch
// and appended, which is the only ordering that is available without delaying
// output indefinitely.
func streamMergedLog(ctx context.Context, consolePath, eventsPath string, follow bool, w io.Writer) error {
	tails := []*logTail{
		{path: consolePath, sourceOrder: mergedConsoleSource},
		{path: eventsPath, sourceOrder: mergedEventsSource},
	}

	for {
		var batch []mergedLogLine
		for _, tail := range tails {
			lines, err := tail.drain()
			if err != nil {
				return err
			}
			batch = append(batch, lines...)
		}

		if !follow {
			for _, tail := range tails {
				batch = append(batch, tail.flushPartial()...)
			}
		}
		sortMergedLines(batch)
		if err := writeMergedLines(w, batch); err != nil {
			return err
		}
		if !follow {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(logMergePollInterval):
		}
	}
}

// consoleTimestampPattern matches a leading wall-clock timestamp as written by
// the VMM console, the guest kernel's own log lines and slog's text handler.
var consoleTimestampPattern = regexp.MustCompile(
	`^(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?)`)

var timestampLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999Z0700",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
}

// lineTimestamp extracts a wall-clock timestamp from a log line. Structured
// guest event records carry `ts` (or slog's `time`); plain console lines may
// carry a leading timestamp. Lines with neither are reported as unparseable so
// the caller can preserve their file order.
func lineTimestamp(line string) (time.Time, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(trimmed, "{") {
		var record struct {
			TS   string `json:"ts"`
			Time string `json:"time"`
		}
		if err := json.Unmarshal([]byte(trimmed), &record); err == nil {
			for _, candidate := range []string{record.TS, record.Time} {
				if candidate == "" {
					continue
				}
				if ts, ok := parseTimestamp(candidate); ok {
					return ts, true
				}
			}
		}
		return time.Time{}, false
	}

	trimmed = strings.TrimPrefix(trimmed, "time=")
	token := consoleTimestampPattern.FindString(trimmed)
	if token == "" {
		return time.Time{}, false
	}
	return parseTimestamp(token)
}

func parseTimestamp(raw string) (time.Time, bool) {
	for _, layout := range timestampLayouts {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts.UTC(), true
		}
	}
	return time.Time{}, false
}
