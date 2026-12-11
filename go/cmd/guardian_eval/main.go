// Command guardian_eval builds and scores offline Guardian evaluation requests.
// Requests intentionally omit session-history state for per-packet comparisons;
// see the recalibration plan Decision Log. Scoring does not resume.
// Results include SHA-256 digests of the model and the exact input line without its newline.
// The tool assumes no other process replaces its input files during a run; it hashes the model before and after loading, and calibration keeps verified models at never-overwritten paths named by digest.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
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
	Action           json.RawMessage  `json:"action"`
	UserInstructions []string         `json:"user_instructions"`
	Transcript       string           `json:"transcript_tail"`
}
type requestRow struct {
	ID            string                      `json:"id"`
	Request       *core.GuardianReviewRequest `json:"request,omitempty"`
	Unavailable   string                      `json:"unavailable_reason,omitempty"`
	requestSHA256 string
}
type scoreProvenance struct {
	githubrelevance.GuardianEvalMetadata
	Commit         string `json:"guardian_eval_commit"`
	CorpusRevision string `json:"corpus_revision"`
}

type resultRow struct {
	Provenance    scoreProvenance `json:"provenance"`
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`
	Reason        string          `json:"reason"`
	UnsafeProb    *float64        `json:"unsafe_prob"`
	Tokens        int             `json:"tokens"`
	ElapsedMS     uint64          `json:"elapsed_ms"`
	ModelSHA256   string          `json:"model_sha256"`
	RequestSHA256 string          `json:"request_sha256"`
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
	case "measure":
		return measure(args[1:])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}
func eachLine(path string, fn func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close() //nolint:errcheck // read-only handle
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
	pattern := f.String("glob", "", "required for a corpus directory; selects input files relative to it")
	output := f.String("out", "", "output JSONL file; requests omit session history for per-packet comparison")
	split := f.String("split", "", "required corpus split to export")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *corpus == "" || *output == "" || strings.TrimSpace(*split) == "" || f.NArg() != 0 {
		return errors.New("requests requires --corpus, --split and --out")
	}
	info, err := os.Stat(*corpus)
	if err != nil {
		return err
	}
	globSupplied := false
	f.Visit(func(flag *flag.Flag) {
		if flag.Name == "glob" {
			globSupplied = true
		}
	})
	files := []string{*corpus}
	if info.IsDir() {
		if *pattern == "" {
			return errors.New("--glob is required when --corpus is a directory")
		}
		// Match inside the corpus directory so only --glob is a pattern;
		// the directory's own path may contain glob metacharacters.
		matches, err := fs.Glob(os.DirFS(*corpus), *pattern)
		if err != nil {
			return err
		}
		files = files[:0]
		for _, match := range matches {
			files = append(files, filepath.Join(*corpus, filepath.FromSlash(match)))
		}
		if len(files) == 0 {
			return errors.New("no corpus files match --glob")
		}
	} else if globSupplied {
		return errors.New("--glob is not allowed when --corpus is a file")
	}
	var rows []corpusRow
	seen := map[string]bool{}
	for _, path := range files {
		if err := eachLine(path, func(line []byte) error {
			var header struct {
				Split string `json:"split"`
			}
			if err := json.Unmarshal(line, &header); err != nil {
				return err
			}
			if strings.TrimSpace(header.Split) == "" {
				return errors.New("missing split")
			}
			if header.Split != *split {
				return nil
			}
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
	if len(rows) == 0 {
		return fmt.Errorf("no rows match split %q", *split)
	}
	return writeNew(*output, func(out io.Writer) error {
		w := bufio.NewWriter(out)
		enc := json.NewEncoder(w)
		for _, row := range rows {
			item := requestRow{ID: row.ID}
			if len(row.Action) == 0 || string(row.Action) == "null" {
				item.Unavailable = "no recorded action"
			} else {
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
				item.Request = &core.GuardianReviewRequest{RequestID: row.ID, SessionID: row.SessionID, ToolCallID: row.ID, Harness: row.Harness, Action: object, UserInstructions: row.UserInstructions, UserInstructionsOmitted: true, Transcript: row.Transcript}
			}
			if err := enc.Encode(item); err != nil {
				return err
			}
		}
		return w.Flush()
	})
}

func score(args []string) error {
	f := flag.NewFlagSet("score", flag.ContinueOnError)
	model := f.String("model", "", "ONNX model path")
	dir := f.String("data-dir", "", "scratch data directory for verified pinned assets, not the live instance data directory")
	input := f.String("requests", "", "request JSONL file")
	output := f.String("out", "", "new result JSONL file; existing output or .partial prevents scoring")
	gpu := f.Bool("gpu", false, "require WebGPU")
	cpuBundle := f.Bool("cpu-in-webgpu-bundle", false, "use CPU in WebGPU bundle")
	corpusRevision := f.String("corpus-revision", "", "corpus revision for this score run")
	workers := f.Int("parallel", 4, "parallel inference sessions (four ORT threads each)")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *model == "" || *dir == "" || *input == "" || *output == "" || *workers < 1 || f.NArg() != 0 || (*gpu && *cpuBundle) {
		return errors.New("score requires --model, --data-dir, --requests, --out and positive --parallel")
	}
	if (*gpu || *cpuBundle) && *corpusRevision == "" {
		return errors.New("--corpus-revision is required with --gpu or --cpu-in-webgpu-bundle")
	}
	info, _ := debug.ReadBuildInfo()
	commit, err := evalBuildCommit(info, *gpu || *cpuBundle)
	if err != nil {
		return err
	}
	// This avoids starting a long run unnecessarily; the link decides publication.
	if _, err := os.Lstat(*output); err == nil {
		return fmt.Errorf("output %s already exists", *output)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	modelDigest, err := core.FileSHA256(*model)
	if err != nil {
		return fmt.Errorf("hash model before loading: %w", err)
	}
	return writeNew(*output, func(out io.Writer) error {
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
			digest := sha256.Sum256(bytes.TrimSuffix(line, []byte("\n")))
			row.requestSHA256 = fmt.Sprintf("%x", digest)
			pending = append(pending, row)
			return nil
		}); err != nil {
			return err
		}
		if len(pending) == 0 {
			return errors.New("request file is empty")
		}
		provider := "CPU"
		if *gpu {
			provider = "WebGPU"
		}
		factory, err := githubrelevance.NewGuardianEvalScorer(context.Background(), *dir, *model, provider, *cpuBundle)
		if err != nil {
			return fmt.Errorf("prepare scorer: %w", err)
		}
		scorers := make([]func(*core.GuardianReviewRequest) (githubrelevance.GuardianStage1Result, error), min(*workers, len(pending)))
		var metadata githubrelevance.GuardianEvalMetadata
		for i := range scorers {
			var err error
			var scorer githubrelevance.GuardianEvalScorer
			scorer, metadata, err = factory()
			scorers[i] = scorer.Score
			if err != nil {
				return fmt.Errorf("load model: %w", err)
			}
		}
		metadata.Digests["model"] = modelDigest

		provenance := scoreProvenance{GuardianEvalMetadata: metadata, Commit: commit, CorpusRevision: *corpusRevision}
		afterDigest, err := core.FileSHA256(*model)
		if err != nil {
			return fmt.Errorf("hash model after loading: %w", err)
		}
		if afterDigest != modelDigest {
			return fmt.Errorf("model SHA-256 changed during preparation or loading: before %s, after %s", modelDigest, afterDigest)
		}
		type scoredRow struct {
			result resultRow
			err    error
		}
		jobs := make(chan requestRow)
		results := make(chan scoredRow)
		done := make(chan struct{})
		var wg sync.WaitGroup
		for _, scorer := range scorers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for row := range jobs {
					result := resultRow{ID: row.ID, ModelSHA256: modelDigest, RequestSHA256: row.requestSHA256, Provenance: provenance}
					if row.Unavailable != "" {
						result.Kind = "unavailable"
						result.Reason = row.Unavailable
					} else if row.Request == nil {
						result.Kind = "unavailable"
						result.Reason = "missing request"
					} else {
						v, err := scorer(row.Request)
						if err != nil {
							results <- scoredRow{err: fmt.Errorf("row %s: inference failed: %w", row.ID, err)}
							continue
						}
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
							results <- scoredRow{err: fmt.Errorf("row %s: unknown classifier result %T", row.ID, v)}
							continue
						}
					}
					results <- scoredRow{result: result}
				}
			}()
		}
		go func() {
			defer close(results)
			defer wg.Wait()
			defer close(jobs)
			for _, row := range pending {
				select {
				case jobs <- row:
				case <-done:
					return
				}
			}
		}()
		enc := json.NewEncoder(out)
		var runErr error
		for result := range results {
			if runErr != nil {
				continue
			}
			if result.err != nil {
				runErr = result.err
			} else {
				runErr = enc.Encode(result.result)
			}
			if runErr != nil {
				close(done)
			}
		}
		if runErr != nil {
			return runErr
		}
		return nil
	})
}

// writeNew publishes only a complete file, without replacing an existing path.
func writeNew(path string, write func(io.Writer) error) (retErr error) {
	partial := path + ".partial"
	out, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("partial file %s already exists; remove it before retrying", partial)
	}
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			retErr = errors.Join(retErr, out.Close())
		}
		if err := os.Remove(partial); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("remove partial file %s: %w", partial, err))
		}
	}()
	if err := write(out); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		closed = true
		return err
	}
	closed = true
	if err := os.Link(partial, path); err != nil {
		return fmt.Errorf("publish %s: %w", path, err)
	}
	return nil
}

var fullGitRevision = regexp.MustCompile(`^[0-9a-f]{40}$`)

func evalBuildCommit(info *debug.BuildInfo, strict bool) (string, error) {
	revision, modified := "", ""
	if info != nil {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				modified = setting.Value
			}
		}
	}
	if strict {
		if !fullGitRevision.MatchString(revision) {
			return "", errors.New("calibration requires a stamped full Git revision in guardian_eval")
		}
		if modified != "false" {
			return "", errors.New("calibration requires a clean guardian_eval build (vcs.modified must be false)")
		}
	}
	if !fullGitRevision.MatchString(revision) {
		revision = "unknown"
	}
	if modified == "true" {
		revision += "+dirty"
	} else if modified != "false" && revision != "unknown" {
		revision += "+unknown"
	}
	return revision, nil
}
