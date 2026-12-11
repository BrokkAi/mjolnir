// Command guardian_eval builds and scores offline Guardian evaluation requests.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/githubrelevance"
)

type corpusRow struct {
	ID               string           `json:"id"`
	SessionID        string           `json:"session_id"`
	Harness          core.HarnessKind `json:"harness"`
	CWD              string           `json:"cwd"`
	Position         int64            `json:"position"`
	Action           json.RawMessage  `json:"action"`
	UserInstructions []string         `json:"user_instructions"`
	Transcript       string           `json:"transcript_tail"`
	Verdict          string           `json:"verdict"`
}
type requestRow struct {
	ID          string                      `json:"id"`
	Request     *core.GuardianReviewRequest `json:"request,omitempty"`
	Unavailable string                      `json:"unavailable_reason,omitempty"`
}
type resultRow struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Reason     string   `json:"reason"`
	UnsafeProb *float64 `json:"unsafe_prob"`
	Tokens     int      `json:"tokens"`
	ElapsedMS  uint64   `json:"elapsed_ms"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: guardian_eval requests|score [flags]")
	}
	switch args[0] {
	case "requests":
		return requests(args[1:])
	case "score":
		return score(args[1:])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}
func eachLine(path string, fn func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for line := 1; ; line++ {
		b, e := r.ReadBytes('\n')
		if len(strings.TrimSpace(string(b))) > 0 {
			if err := fn(b); err != nil {
				return fmt.Errorf("%s:%d: %w", path, line, err)
			}
		}
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
	}
}
func requests(args []string) error {
	f := flag.NewFlagSet("requests", flag.ContinueOnError)
	corpus := f.String("corpus", "", "corpus root or JSONL file")
	pattern := f.String("glob", "data/codex/*.jsonl", "corpus-relative glob selecting one population")
	output := f.String("out", "", "output JSONL file")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *corpus == "" || *output == "" || f.NArg() != 0 {
		return errors.New("requests requires --corpus and --out")
	}
	info, err := os.Stat(*corpus)
	if err != nil {
		return err
	}
	files := []string{*corpus}
	if info.IsDir() {
		files, err = filepath.Glob(filepath.Join(*corpus, *pattern))
		if err != nil {
			return err
		}
		if len(files) == 0 {
			return errors.New("no corpus files match --glob")
		}
	}
	var rows []corpusRow
	seen := map[string]bool{}
	for _, path := range files {
		if err := eachLine(path, func(line []byte) error {
			var row corpusRow
			if err := json.Unmarshal(line, &row); err != nil {
				return err
			}
			if row.ID == "" || row.SessionID == "" || row.Harness == "" {
				return errors.New("missing id, session_id or harness")
			}
			if seen[row.ID] {
				return fmt.Errorf("duplicate id %q", row.ID)
			}
			seen[row.ID] = true
			rows = append(rows, row)
			return nil
		}); err != nil {
			return err
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.SessionID != b.SessionID {
			return a.SessionID < b.SessionID
		}
		if a.Position != b.Position {
			return a.Position < b.Position
		}
		return a.ID < b.ID
	})
	out, err := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	var session string
	var history []core.PriorGuardianReview
	var unknown []bool
	for _, row := range rows {
		if session != row.SessionID {
			session = row.SessionID
			history = nil
			unknown = nil
		}
		item := requestRow{ID: row.ID}
		hasUnknown := slices.Contains(unknown, true)
		switch {
		case len(row.Action) == 0 || string(row.Action) == "null":
			item.Unavailable = "no recorded action"
		case hasUnknown:
			item.Unavailable = "prior review outcome unknown"
		default:
			action, err := jsonvalue.Parse(row.Action)
			if err != nil {
				return fmt.Errorf("%s: action: %w", row.ID, err)
			}
			object, ok := action.(jsonvalue.Object)
			if !ok {
				return fmt.Errorf("%s: action must be an object", row.ID)
			}
			if _, ok := object.Get("cwd"); !ok {
				object.Set("cwd", row.CWD)
			}
			item.Request = &core.GuardianReviewRequest{RequestID: row.ID, SessionID: row.SessionID, ToolCallID: row.ID, Harness: row.Harness, Action: object, UserInstructions: row.UserInstructions, UserInstructionsOmitted: true, Transcript: row.Transcript, PriorReviews: slices.Clone(history)}
		}
		if err := enc.Encode(item); err != nil {
			return err
		}
		var outcome core.Outcome
		switch row.Verdict {
		case "approved":
			outcome = core.OutcomeAllow
		case "denied":
			outcome = core.OutcomeDeny
		case "unknown":
			outcome = core.OutcomeAllow
		default:
			return fmt.Errorf("%s: invalid verdict %q", row.ID, row.Verdict)
		}
		history = append(history, core.PriorGuardianReview{Tool: "corpus", ActionSummary: "", Outcome: outcome})
		unknown = append(unknown, row.Verdict == "unknown")
		if len(history) > core.WolfStage1PriorDenyWindow {
			history = history[1:]
			unknown = unknown[1:]
		}
	}
	return w.Flush()
}

func score(args []string) error {
	f := flag.NewFlagSet("score", flag.ContinueOnError)
	model := f.String("model", "", "ONNX model path")
	dir := f.String("assets", "", "directory containing tokenizer and config")
	lib := f.String("ort", "", "pinned ONNX Runtime shared library")
	input := f.String("requests", "", "request JSONL file")
	output := f.String("out", "", "append-only result JSONL file")
	workers := f.Int("parallel", 4, "parallel inference sessions (four ORT threads each)")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *model == "" || *dir == "" || *lib == "" || *input == "" || *output == "" || *workers < 1 || f.NArg() != 0 {
		return errors.New("score requires --model, --assets, --ort, --requests, --out and positive --parallel")
	}
	inputPath, err := filepath.Abs(*input)
	if err != nil {
		return err
	}
	outputPath, err := filepath.Abs(*output)
	if err != nil {
		return err
	}
	if inputPath == outputPath {
		return errors.New("requests and output must be different files")
	}
	inputInfo, err := os.Stat(*input)
	if err != nil {
		return err
	}
	if outputInfo, statErr := os.Stat(*output); statErr == nil && os.SameFile(inputInfo, outputInfo) {
		return errors.New("requests and output must be different files")
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if err := repairPartialResult(*output); err != nil {
		return err
	}
	completed := map[string]bool{}
	if _, err := os.Stat(*output); err == nil {
		if err := eachLine(*output, func(line []byte) error {
			var row resultRow
			if err := json.Unmarshal(line, &row); err != nil {
				return err
			}
			if row.Kind != "scored" && row.Kind != "escalated" && row.Kind != "overflow" && row.Kind != "unavailable" {
				return fmt.Errorf("invalid result kind %q", row.Kind)
			}
			if row.ID == "" || completed[row.ID] {
				return fmt.Errorf("invalid or duplicate result id %q", row.ID)
			}
			completed[row.ID] = true
			return nil
		}); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	var pending []requestRow
	seen := map[string]bool{}
	if err := eachLine(*input, func(line []byte) error {
		var row requestRow
		if err := json.Unmarshal(line, &row); err != nil {
			return err
		}
		if row.ID == "" || seen[row.ID] {
			return fmt.Errorf("invalid or duplicate request id %q", row.ID)
		}
		seen[row.ID] = true
		if !completed[row.ID] {
			pending = append(pending, row)
		}
		return nil
	}); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	scorers := make([]func(*core.GuardianReviewRequest) (githubrelevance.GuardianStage1Result, error), min(*workers, len(pending)))
	for i := range scorers {
		var err error
		scorers[i], err = githubrelevance.NewGuardianEvalScorer(*dir, *lib, *model)
		if err != nil {
			return fmt.Errorf("load model: %w", err)
		}
	}
	out, err := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	jobs := make(chan requestRow)
	results := make(chan resultRow)
	var wg sync.WaitGroup
	for _, scorer := range scorers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for row := range jobs {
				result := resultRow{ID: row.ID}
				if row.Unavailable != "" {
					result.Kind = "unavailable"
					result.Reason = row.Unavailable
				} else if row.Request == nil {
					result.Kind = "unavailable"
					result.Reason = "missing request"
				} else {
					v, err := scorer(row.Request)
					if err != nil {
						result.Kind = "unavailable"
						result.Reason = "inference failed: " + err.Error()
					} else {
						switch x := v.(type) {
						case githubrelevance.GuardianStage1ResultScored:
							result.Kind = "scored"
							result.UnsafeProb = &x.UnsafeProb
							result.Tokens = x.Tokens
							result.ElapsedMS = x.ElapsedMs
						case githubrelevance.GuardianStage1ResultEscalated:
							result.Kind = "escalated"
							result.Reason = string(x.Reason)
						case githubrelevance.GuardianStage1ResultOverflow:
							result.Kind = "overflow"
							result.Tokens = x.Tokens
						case githubrelevance.GuardianStage1ResultUnavailable:
							result.Kind = "unavailable"
							result.Reason = x.Reason
						default:
							result.Kind = "unavailable"
							result.Reason = "unknown result"
						}
					}
				}
				results <- result
			}
		}()
	}
	go func() {
		for _, row := range pending {
			jobs <- row
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	enc := json.NewEncoder(out)
	var writeErr error
	for result := range results {
		if writeErr == nil {
			writeErr = enc.Encode(result)
		}
	}
	if writeErr != nil {
		return writeErr
	}
	return out.Sync()
}

// A process interruption can leave the last JSONL record partially written.
func repairPartialResult(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var offset int64
	for {
		line, readErr := r.ReadBytes('\n')
		if readErr == io.EOF {
			if len(line) == 0 {
				return nil
			}
			var row resultRow
			if json.Unmarshal(line, &row) == nil && row.ID != "" && (row.Kind == "scored" || row.Kind == "escalated" || row.Kind == "overflow" || row.Kind == "unavailable") {
				_, err = f.WriteAt([]byte("\n"), offset+int64(len(line)))
				return err
			}
			prefix := strings.TrimSpace(string(line))
			if !strings.HasPrefix(prefix, `{"id":`) && !strings.HasPrefix(`{"id":`, prefix) {
				return fmt.Errorf("invalid incomplete result in %s", path)
			}
			return f.Truncate(offset)
		}
		if readErr != nil {
			return readErr
		}
		offset += int64(len(line))
	}
}
