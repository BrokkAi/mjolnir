package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/githubrelevance"
)

var errGPUProcessNotListed = errors.New("process not listed")

func gpuMemory() (uint64, error) {
	out, err := core.RunCapturingStdout(exec.Command("nvidia-smi", "--query-compute-apps=pid,used_memory", "--format=csv,noheader,nounits"))
	if err != nil {
		return 0, err
	}
	if !out.Status.Success() {
		return 0, errors.New("nvidia-smi failed")
	}
	return gpuProcessMemory(out.Stdout, os.Getpid())
}

func gpuProcessMemory(data []byte, pid int) (uint64, error) {
	var total uint64
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, ",")
		if len(fields) != 2 || strings.TrimSpace(fields[0]) != strconv.Itoa(pid) {
			continue
		}
		value, err := strconv.ParseUint(strings.TrimSpace(fields[1]), 10, 64)
		if err != nil {
			return 0, err
		}
		found = true
		total += value
	}
	if !found {
		return 0, errGPUProcessNotListed
	}
	return total, nil
}

type gpuPeakSample struct {
	peak    uint64
	sampled bool
	err     error
}

// sampleGPUPeak excludes queries that start or finish after inference ends.
func sampleGPUPeak(done <-chan struct{}, query func() (uint64, error)) gpuPeakSample {
	var result gpuPeakSample
	for {
		select {
		case <-done:
			return result
		default:
		}
		value, err := query()
		select {
		case <-done:
			return result
		default:
		}
		if err != nil {
			result.err = err
			return result
		}
		if !result.sampled || value > result.peak {
			result.peak = value
		}
		result.sampled = true
		select {
		case <-done:
			return result
		case <-time.After(20 * time.Millisecond):
		}
	}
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
	factory, err := githubrelevance.NewGuardianEvalScorer(context.Background(), *dir, *model, provider, *cpuBundle)
	if err != nil {
		return err
	}
	runtime.GC()
	metric, before, err := hostMemory()
	if err != nil {
		return err
	}
	scorer, metadata, err := factory()
	if err != nil {
		return err
	}
	runtime.GC()
	_, after, err := hostMemory()
	if err != nil {
		return err
	}
	fmt.Printf("provider=%s target=%s\n%s=%.1f\n", metadata.Provider, metadata.Target, metric, float64(int64(after)-int64(before))/(1024*1024))
	available := true
	failureReason := func(err error) string {
		if errors.Is(err, errGPUProcessNotListed) {
			return "process not listed"
		}
		return "nvidia-smi_failed"
	}
	unavailable := func(reason string) {
		if available {
			available = false
			fmt.Printf("gpu_memory=unavailable reason=%s\n", reason)
		}
	}
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		unavailable("nvidia-smi_not_found")
	} else if n, err := gpuMemory(); err != nil {
		unavailable(failureReason(err))
	} else {
		fmt.Printf("gpu_mib_after_load=%d\n", n)
	}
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
		var peak uint64
		sampled := false
		for i := 0; i < 21; i++ {
			done := make(chan struct{})
			samples := make(chan gpuPeakSample, 1)
			start := time.Now()
			if available {
				go func() { samples <- sampleGPUPeak(done, gpuMemory) }()
			}
			result, err := scorer.Score(&r)
			close(done)
			elapsed := time.Since(start)
			if available {
				sample := <-samples
				if sample.err != nil {
					unavailable(failureReason(sample.err))
				}
				if sample.sampled {
					if !sampled || sample.peak > peak {
						peak = sample.peak
					}
					sampled = true
				}
			}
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
		slices.Sort(timings)
		name := "short"
		if target == 2048 {
			name = "medium"
		} else if target == 6099 {
			name = "long"
		}
		fmt.Printf("%s_p50_ms=%.1f %s_p95_ms=%.1f tokens=%d\n", name, timings[9], name, timings[18], tokens)
		if available {
			time.Sleep(3 * time.Second)
			idle, err := gpuMemory()
			if err != nil {
				unavailable(failureReason(err))
			} else {
				if sampled {
					fmt.Printf("gpu_mib_peak_%d=%d\n", tokens, peak)
				} else {
					fmt.Printf("gpu_mib_peak_%d=unavailable reason=no in-flight sample\n", tokens)
				}
				fmt.Printf("gpu_mib_idle_%d=%d\n", tokens, idle)
			}
		}
	}
	return nil
}
