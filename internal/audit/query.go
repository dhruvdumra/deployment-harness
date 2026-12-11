package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"time"
)

// Query selects audit entries. Zero fields match everything.
type Query struct {
	Since    time.Time
	Env      string
	Tool     string // exact name or a pattern such as propose_*
	Status   string
	ChangeID string
	Limit    int // newest entries to return; 0 means 50
}

// maxLine bounds one audit line; longer lines are skipped (and counted).
const maxLine = 1 << 20

// Read returns the newest entries matching q, newest first, and how many
// lines could not be parsed. A missing log is not an error: nothing has been
// recorded yet.
func Read(file string, q Query) (entries []Entry, unreadable int, err error) {
	if q.Limit <= 0 {
		q.Limit = 50
	}
	if q.Tool != "" {
		if _, err := path.Match(q.Tool, ""); err != nil {
			return nil, 0, fmt.Errorf("invalid tool pattern %q", q.Tool)
		}
	}
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	ring := make([]Entry, 0, q.Limit)
	next := 0
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, rerr := readLine(r)
		if len(line) > 0 {
			e, ok := parse(line)
			switch {
			case !ok:
				unreadable++
			case q.matches(e):
				if len(ring) < q.Limit {
					ring = append(ring, e)
				} else {
					ring[next] = e
				}
				next = (next + 1) % q.Limit
			}
		}
		if rerr != nil {
			if errors.Is(rerr, errTooLong) {
				unreadable++
				continue
			}
			break
		}
	}
	// Unroll the ring, newest first.
	out := make([]Entry, 0, len(ring))
	for i := range ring {
		out = append(out, ring[(next-1-i+2*len(ring))%len(ring)])
	}
	return out, unreadable, nil
}

var errTooLong = errors.New("line too long")

// readLine returns the next line without its newline. Lines over maxLine
// are consumed and reported as errTooLong.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return line, err
		}
		if len(line)+len(chunk) > maxLine {
			for isPrefix && err == nil {
				_, isPrefix, err = r.ReadLine()
			}
			return nil, errTooLong
		}
		line = append(line, chunk...)
		if !isPrefix {
			return line, nil
		}
	}
}

func parse(line []byte) (Entry, bool) {
	var e Entry
	if err := json.Unmarshal(line, &e); err != nil || e.TS == "" || e.Tool == "" {
		return Entry{}, false
	}
	return e, true
}

func (q Query) matches(e Entry) bool {
	if q.Env != "" && e.Env != q.Env {
		return false
	}
	if q.Status != "" && e.Status != q.Status {
		return false
	}
	if q.ChangeID != "" && e.ChangeID != q.ChangeID {
		return false
	}
	if q.Tool != "" {
		if ok, _ := path.Match(q.Tool, e.Tool); !ok {
			return false
		}
	}
	if !q.Since.IsZero() {
		ts, err := time.Parse(time.RFC3339Nano, e.TS)
		if err != nil || ts.Before(q.Since) {
			return false
		}
	}
	return true
}
