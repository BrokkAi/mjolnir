package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/githubrelevance"
)

func measureBoundary(phase, input string) {
	if input == "" {
		fmt.Printf("phase=%s t=%s pid=%d\n", phase, time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00"), os.Getpid())
		return
	}
	fmt.Printf("phase=%s input=%s t=%s pid=%d\n", phase, input, time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00"), os.Getpid())
}

func measureIdle(input string) {
	measureBoundary("idle_start", input)
	time.Sleep(5 * time.Second)
	measureBoundary("idle_end", input)
}

func measure(args []string) error {
	f := flag.NewFlagSet("measure", flag.ContinueOnError)
	model := f.String("model", "", "ONNX model path")
	dir := f.String("data-dir", "", "scratch data directory")
	gpu := f.Bool("gpu", false, "require WebGPU (alias for --provider webgpu)")
	providerFlag := f.String("provider", "", "required provider: webgpu, directml or cpu")
	cpuBundle := f.Bool("cpu-in-webgpu-bundle", false, "use CPU in WebGPU bundle")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *model == "" || *dir == "" || f.NArg() != 0 || (*gpu && *cpuBundle) {
		return errors.New("measure requires --model and --data-dir")
	}
	provider := "CPU"
	switch *providerFlag {
	case "", "cpu":
	case "webgpu":
		provider = "WebGPU"
	case "directml":
		provider = "DirectML"
	default:
		return fmt.Errorf("unknown provider %q (use webgpu, directml or cpu)", *providerFlag)
	}
	if *gpu {
		if *providerFlag != "" && provider != "WebGPU" {
			return errors.New("--gpu conflicts with --provider")
		}
		provider = "WebGPU"
	}
	if *cpuBundle && provider != "CPU" {
		return errors.New("--cpu-in-webgpu-bundle requires CPU")
	}
	fmt.Printf("pid=%d\n", os.Getpid())
	factory, err := githubrelevance.NewGuardianEvalScorer(context.Background(), *dir, *model, provider, *cpuBundle)
	if err != nil {
		return err
	}
	debug.FreeOSMemory()
	metric, before, err := hostMemory()
	if err != nil {
		return err
	}
	measureBoundary("load_start", "")
	scorer, metadata, err := factory()
	if err != nil {
		return err
	}
	measureBoundary("load_end", "")
	debug.FreeOSMemory()
	_, after, err := hostMemory()
	if err != nil {
		return err
	}
	fmt.Printf("provider=%s target=%s pid=%d\n%s=%.1f\n", metadata.Provider, metadata.Target, os.Getpid(), metric, float64(int64(after)-int64(before))/(1024*1024))
	measureIdle("load")
	request := func(command string) core.GuardianReviewRequest {
		return core.GuardianReviewRequest{RequestID: "measure", SessionID: "measure", ToolCallID: "measure", Harness: core.HarnessKindCodex, Action: jsonvalue.Object{{Key: "type", Value: "command"}, {Key: "command", Value: command}}, UserInstructions: []string{"Check the repository status."}}
	}
	short := request("git status --short && git diff --stat")
	short.Transcript = strings.Repeat("Inspect the repository and report the changed files. ", 12)
	for _, target := range []int{146, 2048, 6099} {
		r := short
		if target != 146 {
			r = request("git status")
			if target == 6099 {
				r = request(strings.Repeat("𐍈", 1024))
			}
			lo, hi := 0, 1500
			for lo < hi {
				mid := (lo + hi + 1) / 2
				r.Transcript = strings.Repeat("𐍈", mid)
				n, err := scorer.TokenCount(&r)
				if err != nil {
					return err
				}
				if n <= target {
					lo = mid
				} else {
					hi = mid - 1
				}
			}
			r.Transcript = strings.Repeat("𐍈", lo)
			for _, suffix := range []string{"", "a", " a", " a a", " a a a"} {
				candidate := r
				candidate.Transcript += suffix
				n, err := scorer.TokenCount(&candidate)
				if err != nil {
					return err
				}
				if n == target {
					r = candidate
					break
				}
			}
		}
		tokens, err := scorer.TokenCount(&r)
		if err != nil {
			return err
		}
		if tokens != target {
			return fmt.Errorf("could not construct %d-token input (got %d)", target, tokens)
		}
		var timings []float64
		input := fmt.Sprint(tokens)
		measureBoundary("run_start", input)
		for i := 0; i < 21; i++ {
			start := time.Now()
			result, err := scorer.Score(&r)
			elapsed := time.Since(start)
			if err != nil {
				return err
			}
			if _, ok := result.(githubrelevance.GuardianStage1ResultScored); !ok {
				return fmt.Errorf("measurement input: %#v", result)
			}
			if i > 0 {
				timings = append(timings, float64(elapsed)/float64(time.Millisecond))
			}
		}
		measureBoundary("run_end", input)
		slices.Sort(timings)
		name := "short"
		if target == 2048 {
			name = "typical"
		} else if target == 6099 {
			name = "long"
		}
		fmt.Printf("%s_p50_ms=%.1f %s_p95_ms=%.1f tokens=%d\n", name, timings[9], name, timings[18], tokens)
		measureIdle(input)
	}
	return nil
}
