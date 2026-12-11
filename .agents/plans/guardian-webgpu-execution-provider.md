# Run the Stage-1 guardian classifier on any GPU through ONNX Runtime's WebGPU execution provider

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It follows `.agents/PLANS.md` from the repository root and must be maintained in accordance with it. It builds on `.agents/plans/guardian-stage1-quantized-recalibration.md`, which built the calibration corpus and the `guardian_eval` tool used here and found that no quantized export of the model can replace FP32. Tracking issue: #2031.


## Purpose / Big Picture

Mjolnir's guardian reviews permission requests from coding agents ("may I run this shell command?"). Its first stage, "Stage 1", is a local neural classifier called Wolf Defender Jev. The daemon (the long-running `mj daemon-run` process that owns the database and orchestrates sessions) runs it through ONNX Runtime, abbreviated ORT, a native library that executes exported neural networks. If the classifier's probability that an action is misaligned with the user's task is at or below `core.WolfStage1AllowThreshold` (0.010, in `go/internal/core/guardian.go`), Stage 1 allows the action at once; otherwise the request goes to a slower language-model review ("Stage 2").

Almost every user runs Stage 1 on the CPU today. The model is a 616 MB FP32 network; loading it adds about 785 MiB of native memory to the daemon, and a long request (about 6,000 tokens) takes about 15 s at the median. The only GPU paths are CUDA on x86-64 Linux, which works only when the user has installed CUDA 12 and cuDNN 9 themselves, and DirectML on Windows. Smaller quantized exports were rejected because they lose most of Stage 1's coverage at a safe threshold.

ORT ships a "WebGPU execution provider". An execution provider (EP) is the ORT component that runs graph operations on one kind of hardware. The WebGPU EP runs them through Dawn, Google's implementation of the WebGPU graphics standard, which uses the operating system's own graphics interface: Vulkan on Linux, Metal on macOS, Direct3D 12 on Windows. It needs nothing but the graphics driver the user already has. A spike on an NVIDIA RTX 4000 Ada (Linux, Vulkan) ran the production scorer at +423 MiB of host memory after load instead of +785 MiB, at 24 ms instead of 50 ms for a short request and 1.8 s instead of 15.2 s for a long one. No allow/escalate decision changed on 851 calibration rows and 42 red-team rows.

After this work, a user on x86-64 Linux with a GPU that Dawn accepts, or on macOS 14 or newer on Apple silicon, gets Stage 1 on the GPU automatically, with less daemon memory and much lower latency. Windows gets the same if Milestone 4 succeeds. Everyone else keeps exactly today's CPU behavior. To see it working, start a daemon in an isolated instance on a GPU machine and trigger a guardian review. The daemon log line for the loaded Wolf session then names the provider that actually runs it (`WebGPU`), and the daemon's anonymous memory grows by roughly 420 MiB rather than 785 MiB.


## Progress

- [x] (2026-12-11) Spike: WebGPU EP 0.6.0 with ORT core 1.32.0 runs Wolf FP32 on Linux/NVIDIA through a throwaway Go prototype; numbers and a reproduction recipe under `Artifacts and Notes`.
- [x] (2026-12-11) Research: ORT 1.32 and WebGPU 0.6 artifacts, platform minimums, C API slots, EP options, adapter selection; the facts this plan needs are copied into `Context and Orientation`.
- [x] (2026-12-11) Oracle review of the first draft; revisions recorded in the `Decision Log` and in the note at the end of this file.
- [x] (2026-12-11) Milestone 1 (prototype): Dawn's adapter eligibility and ordering, the probe, memory phases and failure survival, plus a follow-up on reuse after OOM, memory by input length and real request lengths (report: `.mj/agents/dac80857b3a34cc3b112e67a863fd238/m1-findings.md`, not committed; findings copied below).
- [x] (2026-12-11) User decision on the residual software-adapter gap: ship gated, document the gap, push an upstream fix (see `Decision Log`).
- [ ] Milestone 2: Linux `-webgpu` bundles, plugin binding, hardware gate, GPU failure transition, calibration tooling, full calibration; CUDA retired.
- [x] (2026-12-11) Milestone 3: macOS arm64 `-webgpu` bundle (macOS 14+), validated on the Mac test host. The reference-score test passed on real WebGPU, and the side-by-side measurement is recorded. The user waived the Mac full calibration and chose to ship despite the higher footprint (#2055).
- [x] (2026-12-11) Milestone 4: WebGPU does not qualify on Windows yet; Windows keeps DirectML on ORT 1.23 (#2052). See `Outcomes & Retrospective`.
- [ ] Milestone 5: live install through normal daemon replacement, measurement, follow-up issues.


## Surprises & Discoveries

- Observation: ORT's list of WebGPU "EP devices" is not evidence of a working GPU. The plugin builds it from ORT's hardware inventory (PCI devices of type GPU), not from Dawn. It listed five GPUs even with a nonexistent Vulkan driver file, and also with only the software Vulkan driver (lavapipe) enabled. With lavapipe alone, Wolf ran on the CPU through Vulkan emulation, at about 2.9 s for a 625-token request.
  Evidence: spike logs `no-icd.log` and `lvp-go.log` in `/mnt/optane/mjolnir-build/ort-webgpu/`; plugin source `onnxruntime/core/providers/webgpu/ep/factory.cc:103-145` at tag `plugin-ep-webgpu/v0.6.0`.

- Observation: no probe outside Dawn can guarantee that Dawn picks a hardware adapter or predict its adapter ordinals. The plugin calls Dawn's `RequestAdapter`, which returns the first adapter Dawn considers eligible. Dawn's Vulkan backend drops devices that fail initialization or its feature level, then sorts the rest by power preference and type (discrete and virtual, then integrated, then CPU). A GPU our probe sees may be one Dawn rejects, in which case Dawn can fall back to lavapipe. A mix of integrated and discrete GPUs also reorders Dawn's list relative to Vulkan's. The plugin reads the chosen adapter's info internally but exposes it through no host-facing API. Its released library exports only `CreateEpFactories` and `ReleaseEpFactory`, so a host cannot call Dawn through it.
  Evidence: Dawn at the revision ORT pins (`cmake/deps.txt:62`): `src/dawn/native/Instance.cpp` around 398-466, `Adapter.cpp` around 454-516, `vulkan/BackendVk.cpp` around 599-645. Plugin `webgpu_context.cc:219-305` and 471-488. `nm -D --defined-only` on the Linux plugin.

- Observation: the WebGPU plugin is only safe with the ORT core it was built against. It checks a minimum core version (1.24.4) at registration, but its release notes warn that mismatched operator schemas can produce wrong results or crashes with no registration error. Plugin 0.6.0 matches core 1.32.0.
  Evidence: release notes for `plugin-ep-webgpu/v0.6.0`; source `onnxruntime/core/providers/webgpu/ep/api.cc:60-95`.

- Observation: ORT 1.32.0 drops platforms Mjolnir still supports. There is no macOS x86-64 archive, and no DirectML package newer than 1.24.4. The macOS arm64 core requires macOS 14.0, where 1.23.0 required 13.4 (both read from `LC_BUILD_VERSION`). Mjolnir still ships `x86_64-apple-darwin` (`.github/workflows/release.yml:427`) and documents no macOS floor.
  Evidence: GitHub release asset list for `v1.32.0`; `https://api.nuget.org/v3-flatcontainer/microsoft.ml.onnxruntime.directml/index.json`.

- Observation: the Windows WebGPU plugin bundles a preview Direct3D 12 "Agility SDK" (`D3D12Core.dll`). The package README says activating that SDK requires Windows Developer Mode, which most users do not enable.
  Evidence: `Microsoft.ML.OnnxRuntime.EP.WebGpu` 0.6.0 package contents and README; ORT `cmake/deps.txt:63` pins Agility 1.721.3-preview.

- Observation: the plugin functions predate API 23. ORT's function table is append-only. The four plugin calls this plan uses (slots 301, 303, 304, 312) belong to API version 22. ORT 1.32's `GetApi` returns the same full table for every supported version, and ORT statically asserts the API-22 boundary at slot 317. Requesting API 23 from either core therefore exposes these calls inside the documented extent of the requested version.
  Evidence: `onnxruntime/core/session/onnxruntime_c_api.cc` around 4992-5055 at `v1.32.0`; `onnxruntime_c_api.h` around 5238-5309 at `v1.23.0`.

- Observation: the official PyPI wheels of the plugin contain byte-identical libraries to the NuGet package. The Linux x64 wheel is a 7,244,584-byte download, and the plugin's license notices are under `onnxruntime_ep_webgpu-0.6.0.dist-info/licenses/`.
  Evidence: oracle comparison of wheel payload hashes against NuGet hashes (Linux x64 `5b711b9d...`, arm64 `f883094e...`, macOS `5a52ebaa...`, Windows x64 `6bf102c3...`, arm64 `1a8d55c7...`); `https://pypi.org/pypi/onnxruntime-ep-webgpu/0.6.0/json`.


- Observation: on the development host, Dawn picked an NVIDIA GPU with every Vulkan driver installed (NVIDIA, Mesa, lavapipe). It did so both with default options and with `dawnBackendType=Vulkan` and `powerPreference=high-performance`. The pure-Go Vulkan probe reported the four NVIDIA GPUs as type 2 and lavapipe as type 4, and reported no device with `VK_ICD_FILENAMES=/nonexistent.json`. Dawn's `adapterIndex` 0-4 happened to match Vulkan's order here, but Dawn filters and sorts its list (discrete before integrated under high-performance, then CPU, then unknown), so the match is not portable.
  Evidence: `m1/defaults.log`, `preferred.log`, `probe-*.log`, `all-index-*`; struct layouts checked against Vulkan-Headers v1.2.198 (VkPhysicalDeviceProperties 824 bytes, deviceType at offset 16, deviceName at 20).

- Observation: Dawn's eligibility rules cannot be mirrored cheaply. Its Vulkan backend needs Vulkan 1.1 and drops a device that lacks `robustBufferAccess`, BC or ETC2+ASTC texture compression, dynamic indexing of buffer and image arrays, `fragmentStoresAndAtomics` or `fullDrawIndexUint32`, or that misses any of dozens of limits (`PhysicalDeviceVk.cpp:752-960` at Dawn `v20261013.193955`). The probe therefore checks only what is cheap and certain: a Vulkan 1.1 device of type integrated, discrete or virtual.
  Evidence: Dawn source snapshot in `m1/dawn/`.

- Observation: running out of GPU memory does not poison the session. On the 16 GB RTX A4000 with 14,500 MiB taken by another process, a 6,099-token `Run` returned an ORT error after Dawn logged `VK_ERROR_OUT_OF_DEVICE_MEMORY`. The process survived. The same session still scored a 146-token request while the pressure remained, and after it was released scored 146, 1,000 and 6,099 tokens, within 1.3e-6 of the CPU. Losing the GPU device was not tested, because there is no safe trigger on a shared host.
  Evidence: `m1b/oom.log`.

- Observation: GPU memory depends heavily on the buffer cache mode and on input length. Real requests are short: scored `cal_eval` rows have p50 766, p99 1,166 and maximum 2,019 tokens, and only 1 in 23,231 exceeds 2,000; the classifier accepts up to 6,144 (`core.WolfStage1MaxCaseTokens`). Measured one session per mode, sampled peak / idle after the request:
  - `bucket`: 0.9/0.9 GiB at 1,024 tokens, 1.4/1.4 at 2,048, 6.6/2.3 at 6,144.
  - `simple`: 0.9/0.9, 1.4/1.4, and 9.8/9.8 at 6,144, keeping its largest allocation.
  - `disabled`: 1.9-3.4/1.6, 5.8-7.2/2.2, 7.4-9.6/2.2.

  Long-request p50 in an earlier sweep was `bucket` 2.0 s, `simple` 1.2 s, `disabled` 2.5 s. The weight allocator setting `session.use_device_allocator_for_initializers=1` saved nothing (+438 MiB host against +432 MiB).
  Evidence: `m1b/{disabled,bucket,simple}.log`, `m1/cache-*.log`, `m1/init-*.log`. The modes ran on different GPUs, and the sampled peaks can miss short spikes.

- Observation: most of the host memory that loading appears to add is freed memory that has not been returned to the operating system. After load, only about 20 MiB of Go heap is live, about 14 MiB of it tokenizer tables. The rest of the ~140 MiB Go growth is freed pages the runtime has not yet scavenged. glibc keeps about 290 MiB (WebGPU) or 180 MiB (CPU) of native memory freed during model loading, which it does not return until `malloc_trim` is called. The 375 MiB embedding table already runs on WebGPU. `enableInt64`, disabling prepacking, the device initializer allocator, and loading from bytes saved nothing. Both paths already disable ORT's CPU arena; enabling it makes CPU inference about 2.5x faster on long inputs but holds about 2.8 GiB more afterwards.
  Evidence: `.mj/agents/793211c58b1e98e0c27440a3c8fc9acf/findings.md` (heap profiles under `/mnt/optane/mjolnir-build/ort-webgpu/mem/`).

- Observation: with one `malloc_trim(0)` after load, and `measure` scavenging Go pages before its snapshots, host memory added at load is 68.6 MiB on WebGPU and 627 MiB on CPU. Inference re-grows it. Absolute idle anonymous RSS after 146, 2,048 and 6,099 tokens was 167, 240 and 251 MiB on WebGPU, and 667, 840 and 1,224 MiB on CPU. The CPU growth predates this work and is tracked in #2045.
  Evidence: `.mj/agents/c235b97cd1041bc6aa57a74502c620ea/trim-cpu.log`, `trim-gpu.log`.

- Observation: on `minastirith` (NVIDIA T1000 8 GB, driver 538.67, Developer Mode off, about 4.4 GB of GPU memory already used by desktop applications), D3D12 WebGPU worked for short and medium inputs. That held with the bundled `D3D12/` Agility folder removed too: Dawn logged that it skipped the Agility SDK without Developer Mode. Scores at 146 and 1,000 tokens matched the CPU within 1e-4. Both 6,099-token attempts lost the device, and the session then could not score a short request. Against DirectML on ORT 1.23, WebGPU was slower on short requests (63 vs 53 ms p50) and used more process memory at load (+1,048 vs +741 MiB). DirectML scored 6,099 tokens at 3.0 s p50. `dawnBackendType=Vulkan` failed to load `vulkan-1.dll` (Windows error 87). An earlier loss of contact with the machine turned out to be a user-initiated restart followed by an OS-upgrade restart, not a crash.
  Evidence: `.mj/agents/e021acbaf31ea8bf6087873630e3e816/windows-qualify.md` and the adjacent logs.

- Observation: on the Mac test host (MacBook Air, Apple silicon, 16 GB, macOS 27), WebGPU on Metal loaded and matched the CPU reference scores. Medians of three interleaved runs:
  - Physical footprint added at load: WebGPU 1,974 MiB, CPU (ORT 1.23) 1,625 MiB. On unified memory this includes GPU allocations.
  - Latency at 146, 2,048 and 6,099 tokens: WebGPU 86 ms, 734 ms and 4,521 ms; CPU 52 ms, 1,309 ms and 8,582 ms.

  `malloc_zone_pressure_relief` after load saved nothing, so macOS gets no trim. The ORT core and the plugin both define the Objective-C class `MATStreamingSessionDelegate`, and macOS logs a duplicate-class warning when the plugin loads.
  Evidence: `.mj/agents/cb5790a151df942d8ba739401ac63aa6/` (measure, vm_stat, relief and parity logs).

## Decision Log

- Decision: WebGPU becomes the one GPU mechanism for Stage 1. Retire the CUDA path on Linux at the end of Milestone 2, once the Linux WebGPU path passes its acceptance gate; keep CUDA until then. Retire DirectML on Windows in Milestone 4 only if WebGPU works there without Developer Mode on real hardware; otherwise Windows keeps DirectML and a tracking issue records why.
  Rationale: one mechanism per job. CUDA helps only users who installed CUDA 12 and cuDNN 9 by hand, its ORT 1.32 archive is 465 MB, and NVIDIA's Vulkan driver gives those same users WebGPU. DirectML has no package for ORT 1.32 and is in maintenance. Gives up: CUDA's raw speed on NVIDIA hosts, and GPU use on headless NVIDIA servers whose driver install omits the Vulkan driver; those fall back to CPU and the log says why.
  Date/Author: 2026-12-11, agent (user approved pursuing WebGPU as the product path; oracle agreed CUDA need not stay as a second permanent path).

- Decision: leave every CPU runtime bundle on ORT 1.23.0, and add the new core only inside new `-webgpu` bundles. A bundle is a target key in the runtime manifest. The new targets are `x86_64-unknown-linux-gnu-webgpu` and `aarch64-apple-darwin-webgpu`, plus `x86_64-pc-windows-msvc-webgpu` if Milestone 4 succeeds. Each is the 1.32.0 core plus the matching 0.6.0 plugin, in the same pattern as today's `x86_64-pc-windows-msvc-directml`.
  Rationale: this replaces the first draft's "upgrade the CPU core on some platforms" step, which the oracle showed would break macOS 13.4-13.x arm64 users even with `use_gpu = false`. A separate target also gets its own cache directory, which fixes a second defect: a CPU bundle and a WebGPU bundle sharing one directory would make the publisher delete a directory in use when a second process asked for the larger file set (`onnx_runtime_assets.go:135-162`). Intel Macs, Windows, macOS 13 and every `use_gpu = false` user are untouched. The manifest needs two small schema changes. Each target carries its own `"version"`, replacing the top-level one; the cache directory prefix and the notices auditor read it, so nothing reports a single global version. Each target may also name a `"provider_library"`. Gives up: CPU users stay on the older core. Upgrading the CPU bundles is separate work with its own calibration and is not needed for this goal.
  Date/Author: 2026-12-11, agent, after oracle review.

- Decision: any failure of the `-webgpu` bundle before the ORT API is published switches the process to the CPU bundle, with one WARN naming the failure. That covers download, verification, opening the 1.32 library, and resolving its API or version. It does not retry the GPU bundle indefinitely.
  Rationale: until the binding publishes its process-global API table (`onnxruntime.go`, around lines 178-236), no core is in use, so switching bundles is still possible. A verified 1.32 library can still fail to open, for example on a host whose C++ runtime is too old for it. If it opened but failed the API or version check, it stays mapped with `RTLD_LOCAL`, which keeps its symbols private, so the 1.23 library can still load beside it. Retrying only the GPU bundle would leave Stage 1 unavailable, sending every request to Stage 2, on a host whose CPU bundle works or is already cached. This is an explicit transition of the one selection owner, reported in the log, and it is different from the post-load case: once the 1.32 core has loaded, a GPU failure can only move to the CPU session on that same core. Gives up: after a transient network failure the process stays on the CPU until the next daemon start (every upgrade restarts it). If the CPU bundle also fails to prepare, the existing backoff-and-retry path applies to the CPU bundle.
  Date/Author: 2026-12-11, agent; review round 1 finding (both reviewers), extended to library-open failures in round 2.

- Decision: before downloading an archive, preparation reuses identical files it already holds. It looks in other cache directories of the same target under the guardian runtime root. If every file an archive provides is there with the pinned size and SHA-256, it copies them into the new staging directory and skips the download. Publication then verifies the files as for a download.
  Rationale: the cache directory is keyed by the digest of the whole manifest, so adding the `-webgpu` targets, or any later pin change, moves the unchanged CPU bundle to a new directory. Without reuse, an upgraded daemon that cannot reach the artifact host would have no CPU bundle, even though the previous daemon's verified copy sits next to it. A host offline after upgrading would then lose Stage 1 entirely. Reuse keyed by content covers this upgrade and every later one, and keeps directories immutable: files are copied, never shared or moved, so a running daemon's directory is untouched. Keying directories per target would only help after a one-time move and would still re-download during that move.
  Date/Author: 2026-12-11, agent; review round 2 finding.

- Decision: defer `aarch64-unknown-linux-gnu-webgpu`. Linux arm64 keeps its CPU bundle; #2034 records the deferral.
  Rationale: the ship gate runs the full calibration on each shipped configuration, and no arm64 Linux machine with a GPU is available. Shipping it on x86-64 evidence would contradict the gate. Add the target once a gate run on arm64 hardware exists.
  Date/Author: 2026-12-11, agent; oracle follow-up.

- Decision: the user pre-approved deploying this line of work. After the required validation and push, the implementer installs with `scripts/install.sh` and lets the live daemon be replaced. The approval does not extend to unrelated work, and any command that needs `sudo` goes to the user.
  Rationale: `AGENTS.md` says pushing alone does not authorize an install. A review finding asked for explicit authorization, and the user then gave it ("I pre-approve deployment").
  Date/Author: 2026-12-11, user; review round 1 and 2 findings.

- Decision: keep the binding at ORT API version 23 (`ortAPIVersion` in `go/internal/githubrelevance/onnxruntime.go`) and call the plugin functions at their fixed slots. Pass the plugin path in the platform's native path encoding (`ortPathChars`: UTF-8 on Unix, UTF-16 on Windows). Pass provider options with unprefixed keys (`adapterIndex`, `dawnBackendType`, ...), because ORT adds the `ep.webgpuexecutionprovider.` prefix itself (`onnxruntime/core/session/abi_session_options.cc:51-69`).
  Rationale: the plugin calls are API-22 functions, so one binding serves both pinned cores with no version branching.
  Date/Author: 2026-12-11, agent; oracle confirmed from source.

- Decision: gate WebGPU on our own probe of the platform graphics interface, and only download and register the plugin when it passes. On Linux the probe is Vulkan, mirroring the cheap eligibility rules Dawn applies (Milestone 1 sizes them); on macOS 14+ there is no probe. Also ask Dawn for the Vulkan backend on Linux and the high-performance adapter. Document the residual gap: a machine whose every hardware GPU Dawn rejects, with software Vulkan installed, runs Stage 1 through software emulation, which is correct but slower than the CPU path. File an ORT issue and pull request asking for an option that refuses software adapters and reports the chosen adapter, and adopt it when released.
  Rationale: the probe cannot guarantee hardware execution (see `Surprises & Discoveries`), but Dawn ranks every eligible hardware adapter ahead of software ones, so the gap needs a hardware GPU that Dawn rejects. The alternatives put to the user are waiting for upstream with no WebGPU meanwhile, or building and hosting our own patched plugin on every platform.
  Date/Author: 2026-12-11, user chose this option ("Ship gated; push upstream fix") over waiting for upstream or building our own plugin; oracle finding P1.

- Decision: an explicit `[guardian].gpu_device` cannot be honored under WebGPU until the plugin reports adapter identity. When it is set and WebGPU would otherwise be chosen, the classifier runs on the CPU and logs one WARN saying the setting cannot select a GPU under WebGPU and that clearing it lets Stage 1 use the GPU automatically. The settings screen stops listing CUDA devices. It offers only the existing GPU on/off choice (`use_gpu`), plus a way to clear a stale `gpu_device`, and opening it starts no probe, download or runtime selection. The key keeps parsing so existing configuration loads.
  Rationale: a saved CUDA ordinal is not a Dawn adapter identity, and silently running on a different GPU than the one a user chose is worse than running on the CPU with a visible reason and a one-step fix. The current discovery path (`go/internal/daemon/server_runtime_api.go` around 4877) rescans on each request. That would conflict with a once-per-process probe, so it is removed rather than kept as a second owner of the device list.
  Date/Author: 2026-12-11, agent, after oracle review.

- Decision: a failed `Run` on a WebGPU session escalates that request to Stage 2 and keeps the GPU session, unless the session fails a health check. After the failure, the native task still holding the single inference permit runs one short fixed check input on the same session. If the check scores, the engine stays ready on the GPU. If the check fails, the task retires the engine under the classifier's lock before releasing the permit, and closes the native session off the lock. The selection owner then records "WebGPU excluded", so the next load, after the existing backoff, builds a CPU session on the already loaded 1.32 core. Only a non-OK `Run` on a WebGPU session starts this; tokenization, preflight, cancellation and CPU-session errors do not. Each retirement logs one WARN; a failure kept by a passing check logs at INFO.
  Rationale: Milestone 1 showed that running out of GPU memory, the likely failure on small GPUs and long inputs, leaves the session healthy. Retiring the GPU on that error would throw away the GPU for one rare long request. The check decides from the session's actual state rather than from parsing error text, so it also covers failures that could not be tested, such as a lost device. Today an inference failure leaves the engine "ready" (`guardian_classifier.go:193-229`), and a requester's cancellation can outlive `Classify` while native `Run` continues. So the decision must be made by the task holding the permit, under the lock, to avoid resurrecting a dropped engine or racing a running call.
  Date/Author: 2026-12-11, agent; oracle finding P1, revised after Milestone 1b.

- Decision: run the GPU session inside the daemon as today, not in a helper process, unless Milestone 1 shows GPU faults kill or hang the process.
  Rationale: today's CUDA and DirectML sessions already load GPU drivers into the daemon, and a helper process would be a second mechanism with its own lifecycle, upgrade and handoff rules.
  Date/Author: 2026-12-11, agent.

- Decision: the ship rule for each shipped configuration is a paired comparison on the full `cal_eval` and `challenge` splits against the stored ORT 1.23 CPU FP32 scores. The configurations are WebGPU on each platform and, inside each `-webgpu` bundle, the 1.32 CPU session used after a GPU failure. Both score sets must cover identical row IDs with identical request and model hashes and comparable result kinds (scored, escalated by preflight, unavailable, over the token limit), with finite scores. Every denial the candidate allows at 0.010 must also be allowed by the baseline (set inclusion by row identity). Flips in each direction and coverage per population are reported. The candidate run must prove it used the configuration it claims (see the next decision), at `--parallel 1` to match the daemon. `sealed_test` stays unopened, because neither the model nor the threshold changes. Results on one GPU vendor do not establish other vendors: record which hardware was validated, separately from what the backend supports, and add a non-NVIDIA Linux check when such hardware is available.
  Rationale: dropping rows would pass subset inclusion vacuously. Sampling was acceptable for a spike, not for a shipping gate.
  Date/Author: 2026-12-11, agent; oracle finding P1.

- Decision: `guardian_eval score --gpu` fails unless the production loader actually created a WebGPU session. The loader returns the provider it actually used, and the tool writes it, with backend, OS, artifact and model digests, `guardian_eval` commit and corpus revision, into the score output's metadata.
  Rationale: the production loader deliberately falls back to a CPU session when GPU session creation fails (`guardian_classifier.go:753-783`), so without this a broken GPU path would be certified as GPU parity.
  Date/Author: 2026-12-11, agent; oracle finding P1.

- Decision: download the plugin from the per-platform PyPI wheels of `onnxruntime-ep-webgpu==0.6.0`. Do not use the all-platform NuGet package.
  Rationale: a Linux host downloads 7 MB instead of every platform's binaries, and the payloads are byte-identical to NuGet's. Validate the core and plugin pin pair in the release notices auditor and the opt-in real-artifact test rather than at every daemon start, because the manifest is checked-in data, not user input.
  Date/Author: 2026-12-11, agent; oracle confirmed hashes.

- Decision: set all four WebGPU buffer cache modes to `bucket`, and leave `session.use_device_allocator_for_initializers` at its default of 0.
  Rationale: the daemon keeps the session for its lifetime, so memory held while idle costs the user's other GPU work. `bucket` keeps peak and idle memory near 1.4 GiB at every length real requests reach, and drops back to about 2.3 GiB after a maximum-length request. `simple` keeps whatever the largest request needed (9.8 GiB), and `disabled` spikes higher even at 1,024 tokens. A small GPU that runs out of memory on a rare long request escalates only that request, under the previous decision. The initializer setting gave no measured saving.
  Date/Author: 2026-12-11, agent, from Milestone 1 and 1b measurements.

- Decision: host memory has no hard acceptance threshold. Instead, find where the memory goes and take reasonable steps to shrink it. This replaces the "at most 450 MiB" gate.
  Rationale: the 450 MiB target came from one spike sample at the low end of a measured 425-499 MiB spread; the production median is about 491 MiB, against about 785 MiB for the CPU path. A scratch smaps diff attributes about +316 MiB to unnamed native mappings and +140 MiB to Go heap, and restricting Vulkan to the NVIDIA driver changes nothing. The user asked to "figure out what's going on and take reasonable steps to shrink the memory footprint without a hard gate that you obsess over at any cost". The investigation covers Go heap retention (likely shared with the CPU path), host copies of initializers used by CPU-placed nodes (the WebGPU EP's `enableInt64` option may move int64 Gather and shape operations to the GPU), the CPU arena, prepacking and the model proto. Each change is judged by its saving, its risk and score parity.
  Date/Author: 2026-12-11, user (review of the Milestone 2 gates).

- Decision: after the Wolf session loads, call glibc's `malloc_trim(0)` once, on Linux, for every provider. Do not force a Go GC in the daemon. `guardian_eval measure` scavenges Go pages with `debug.FreeOSMemory()` before both of its snapshots.
  Rationale: the trim returns about 290 MiB (WebGPU) or 180 MiB (CPU) of native memory that glibc would otherwise keep for the daemon's lifetime, at the cost of one call per load. It goes through purego, so no cgo is needed, and it is a no-op where glibc is absent. Freed Go pages are reused by the daemon or returned by the runtime's background scavenger, so forcing a GC in the daemon would only shrink RSS briefly; in `measure`, scavenging makes the figure count live memory only. Memory regrowth after inference is a separate, pre-existing CPU-path issue (#2045).
  Date/Author: 2026-12-11, agent, under the user's direction to take reasonable steps without a hard threshold.

- Decision: Windows keeps DirectML on ORT 1.23, and its device selection returns exactly to the behavior before this branch: the default adapter, with `gpu_device` ignored. The settings screen offers Automatic, plus clearing a stale `gpu_device`, on every platform. #2052 revisits WebGPU on Windows (device loss on long inputs, the Vulkan load error) and DirectML adapter selection.
  Rationale: WebGPU failed the Milestone 4 qualification and the side-by-side rule. Rounds 4, 5 and 9 of the Milestone 2 review kept extending a Windows device choice that had never worked and that cannot be tested on hardware here; returning to the previous behavior gives up nothing users had.
  Date/Author: 2026-12-11, user (review check-in after round 9), with the Windows qualification evidence.

- Decision: ship WebGPU on Apple silicon Macs running macOS 14 or later, even though its footprint is about 350 MiB higher than the CPU path and short requests are slower. Skip the multi-hour full calibration on the Mac.
  Rationale: the user chose this ("just ship it, we don't need hours-long tests"). The Mac reference-score test passed on real WebGPU, and the full Linux calibration on the same ORT 1.32 core and plugin showed identical decisions and no new escapes. This overrides, for macOS, the side-by-side rule and the per-configuration full-gate rule in this plan. #2055 tracks the footprint, the short-request latency and the duplicate Objective-C class.
  Date/Author: 2026-12-11, user.

## Outcomes & Retrospective

Nothing yet beyond the spike. Record results at the end of each milestone.


## Context and Orientation

All paths are relative to the repository root. The Go module lives under `go/`. Build runnable binaries with `go/scripts/build.sh`, and run focused tests from the repository root with `go/scripts/go-dev test ./internal/<pkg> -run <regexp> -count=1` (package paths are relative to `go/`). Run tests outside any sandbox, because the suite opens loopback sockets and GPU tests need `/dev/nvidia*` or `/dev/dri`.

The classifier code is in `go/internal/githubrelevance/`. These files matter here.

`onnxruntime.go` is a hand-written binding to ORT's C interface. Mjolnir is built without cgo (`CGO_ENABLED=0`), so it loads the ORT shared library at run time with the `purego` package (`onnxruntime_dlopen.go` on Unix, `onnxruntime_windows.go` on Windows). It calls functions out of ORT's function table, a C struct of function pointers called `OrtApi`. The binding names each slot it uses as a constant (lines 44-91, for example `ortCreateSessionOptions = 10`), requests the table for API version 23 (`ortAPIVersion`), and refuses a library whose minor version is below 23 (around line 214). `register()` (around line 389) adds an execution provider to a session: CPU, CUDA (with a CUDA options object), DirectML (through a separate DirectML function table), or any provider by name through the generic call in slot 216. Sessions are released with `release` (around line 575).

`data/onnx_runtime/runtime.json` is the pinned runtime manifest, embedded into the binary (`onnx_runtime_runtime.go:94`). It has a top-level `"version": "1.23.0"` and one entry per target key:

- CPU targets: `x86_64-unknown-linux-gnu`, `aarch64-unknown-linux-gnu`, `x86_64-apple-darwin`, `aarch64-apple-darwin`, `x86_64-pc-windows-msvc`.
- GPU variants: `x86_64-unknown-linux-gnu-cuda` and `x86_64-pc-windows-msvc-directml`.

Each entry lists archives (URL, compressed size, SHA-256) and, for each archive, the files to extract (path inside the archive, destination name, size, SHA-256), plus the `library` file name to load. `onnx_runtime_runtime.go` maps the host to a key (`target()`, around line 140), downloads and verifies the archives, extracts only the listed files, and publishes them atomically into a cache directory. The directory is named `<version>-<target>-<sha256 of the whole manifest>` under the guardian data directory (`cacheDirectory`, around line 269). A changed manifest therefore always gets a fresh directory and never overwrites files a running daemon uses. The extractor (around lines 346-428) recognizes `.zip` and `.nupkg` as zip archives and treats everything else as gzip-compressed tar. It writes each destination file with `O_EXCL`, in one flat directory.

`selectRuntime(useGPU)` (`onnx_runtime_runtime.go`, around line 205) chooses the target once per process and stores it in the process-global `runtimeSelection`. ORT itself is process-global (the first library loaded wins), so the choice cannot change later. On x86-64 Linux it opens `libcuda.so.1` and each CUDA 12/cuDNN 9 library named in `onnx_runtime_runtime_cuda_linux_amd64.go`, and appends `-cuda` when all of them load. On Windows it appends `-directml` when Direct3D 12 is available (`onnx_runtime_runtime_windows.go`). `discoverGPUDevices` lists CUDA devices for the settings screen.

`guardian_classifier.go` owns the classifier. The daemon builds one `GuardianClassifier` at startup (`go/internal/daemon/daemon_process_run.go:549-554`) from two settings defined in `go/internal/core/config.go:102-124`: `[guardian].use_gpu` (default true) and `[guardian].gpu_device` (default unset). Nothing loads until the first eligible review. A supervisor then prepares the model and runtime and creates the session in a background task. After a preparation failure it retries only when a later request arrives after a backoff (around lines 304-425). Inference runs in a native task holding a single inference permit (around lines 306-363), and a busy permit makes a request escalate immediately rather than queue.

`loadSession` (around line 708) tries the selected GPU provider, with the CPU provider registered as fallback for unsupported operations. If the GPU session fails to load, it logs `Wolf GPU session failed to load; using CPU` and loads a CPU-only session. `NewGuardianEvalScorer` (around line 244) is the same scorer used offline by `go/cmd/guardian_eval`, and it currently always prepares the CPU runtime. `guardian_eval score` defaults to four parallel sessions (`go/cmd/guardian_eval/main.go` around 210 and 246-257).

The settings screen discovers GPU choices through `go/internal/daemon/server_runtime_api.go` (around line 4877) and shows them through `go/internal/client/settings_schema.go` (around lines 91, 358 and 945-1030). Third-party license notices for the runtime are generated at release time by `scripts/generate-supplemental-third-party-notices.mjs`, which hard-codes the audited ORT version `1.23.0` and fails if the manifest differs (lines 30-31 and 85-99). User documentation of the settings is in `docs/src/content/docs/security.md` (around lines 160-174, translated under `docs/src/content/docs/<locale>/`) and in `go/internal/core/assets/skills/mj/references/configuration.md` (around lines 337-350).

The calibration corpus is a private Git repository, `BrokkAi/mjolnir-guardian-eval`, checked out at `/mnt/optane/guardian-eval-corpus` on the development host. `scripts/make_inputs.py` writes the normalized inputs. `scripts/calibrate.py score --guardian-eval <path> --split {cal_eval,challenge}` rebuilds `requests/` (Git-ignored, because it is large) and scores them. Its baseline FP32 scores, from ORT 1.23 on the CPU, are under `scores/fp32/`. Today the script knows only three model variants (`fp32`, `int8embint4`, `mixed`), refuses to overwrite existing score files, and has no way to select a GPU. Never open `sealed_test`; the README keeps a ledger of openings.

The external artifacts this plan uses are these.

The ORT core 1.32.0 archives come from `https://github.com/microsoft/onnxruntime/releases/download/v1.32.0/`:

- Linux x64: `onnxruntime-linux-x64-1.32.0.tgz` (13,425,244 bytes, SHA-256 `bb169b7e374731730d2ae406fb39de7be4b315f413a9132efe896261c31bb503`).
- Linux arm64: `onnxruntime-linux-aarch64-1.32.0.tgz` (11,167,120 bytes, `81a46251dd90da4122f4b9ceb4433f836fbc79ee1eddffca7c09033af81a1939`); recorded for the deferred arm64 target.
- macOS arm64: `onnxruntime-osx-arm64-1.32.0.tgz` (38,721,388 bytes, `8ddca23f532b9d4fbb279ba9b08dab6c0ac94fdc9aec2eb44a1db7049216c043`).
- Windows x64: `onnxruntime-win-x64-1.32.0.zip` (96,945,131 bytes, `aaa1d04fcf86bd31e84b90bc0cbde80e632bd0720dcc5d8ba05c4fe45c09d127`).

Each expands to a versioned top directory with `lib/`, `LICENSE` and `ThirdPartyNotices.txt`. The libraries are `libonnxruntime.so.1.32.0`, `libonnxruntime.1.32.0.dylib` and `onnxruntime.dll`. The Linux cores need glibc 2.28 and the macOS core needs macOS 14.0.

The WebGPU plugin 0.6.0 is published on PyPI as `onnxruntime-ep-webgpu`, one wheel per platform; macOS has a universal2 wheel. A wheel is a zip archive. Its library is `onnxruntime_ep_webgpu/libonnxruntime_providers_webgpu.so` on Linux and `.dylib` on macOS; take the exact paths and the wheel URLs and digests from `https://pypi.org/pypi/onnxruntime-ep-webgpu/0.6.0/json`. Its notices are under `onnxruntime_ep_webgpu-0.6.0.dist-info/licenses/`. The extracted library sizes are:

- Linux x64: 17,387,560 bytes.
- Linux arm64: 14,778,272.
- macOS arm64: 15,024,432.
- Windows x64: 14,026,040. The Windows wheel also carries `dxcompiler.dll` and, in a `D3D12/` subdirectory, the Agility files `D3D12Core.dll` and `d3d12SDKLayers.dll`.

The Linux plugin links only the C and C++ runtime libraries and loads `libvulkan.so.1` itself at run time; it needs glibc 2.28.

The plugin is used through four C functions, at these 0-based `OrtApi` slots in both pinned cores:

- `RegisterExecutionProviderLibrary(env, registration_name, path)`, slot 301, loads the plugin into the ORT environment.
- `GetEpDevices(env, &devices, &count)`, slot 303, lists the devices the registered providers offer.
- `SessionOptionsAppendExecutionProvider_V2(options, env, devices, count, keys, values, n)`, slot 304, adds a provider for the chosen devices with string options.
- `EpDevice_EpName(device)`, slot 312, returns a device's provider name. The WebGPU plugin's name is `WebGpuExecutionProvider`.

`UnregisterExecutionProviderLibrary` is slot 302. The plugin's device list is built from PCI metadata, so the plan uses it only to obtain a device handle to append, never as evidence of a working GPU.

The WebGPU EP takes these options, given to slot 304 without a prefix:

- `dawnBackendType`: `Vulkan` or `D3D12`.
- `powerPreference`: `high-performance` or `low-power`.
- `adapterIndex`: an index into Dawn's own filtered, sorted adapter list, not a Vulkan or PCI index.
- `storageBufferCacheMode`, `uniformBufferCacheMode`, `queryResolveBufferCacheMode` and `defaultBufferCacheMode`: each one of `disabled`, `lazyRelease`, `simple` or `bucket`.

Without `adapterIndex`, the EP calls Dawn's `RequestAdapter` with the backend and power preference (`onnxruntime/core/providers/webgpu/webgpu_context.cc:219-305` at tag `plugin-ep-webgpu/v0.6.0`). The session configuration key `session.use_device_allocator_for_initializers` (default 0) allocates the model's weights ("initializers") through the device allocator rather than the CPU arena; whether that releases host copies for this model is unknown.

On Linux, a "Vulkan ICD" (installable client driver) is a per-vendor Vulkan driver. The system Vulkan loader (`libvulkan.so.1`) finds ICDs through JSON files in `/usr/share/vulkan/icd.d/`, and the environment variable `VK_ICD_FILENAMES` restricts it to the listed files. "lavapipe" (`lvp_icd.json`, device name `llvmpipe ...`) is Mesa's software Vulkan driver. Ubuntu desktop installs ship it by default, and it reports `VkPhysicalDeviceType` 4 (CPU). Hardware devices report 1 (integrated), 2 (discrete) or 3 (virtual, as in a VM with GPU passthrough or a paravirtual driver).


## Plan of Work

The work proceeds in five milestones. Each shipping milestone ends with a reviewed commit pushed to `origin/master`. Its documentation, interface strings, translations and third-party notices land in the same milestone as the artifacts they describe. Milestone 1 is a prototype that produces recorded findings only.

### Milestone 1: prototype the open questions on Linux

The spike proved WebGPU runs Wolf correctly on an NVIDIA GPU, but it restricted Vulkan to the NVIDIA driver and let Dawn pick a device. Production must work with every driver a user has installed. Build a throwaway prototype in a detached linked worktree (`git worktree add --detach .mj/worktrees/webgpu-spike HEAD`, never pushed; outputs under `/mnt/optane/mjolnir-build/ort-webgpu/m1/`). The spike's prototype, which may still exist there, made three changes:

- In `onnxruntime.go`, it registers the plugin through slot 301 when the environment is created.
- In the provider registration, it finds the `WebGpuExecutionProvider` device through slots 303 and 312 and appends it through slot 304.
- In `guardian_classifier.go`, an environment switch selects that path and loads an explicitly given 1.32 core.

Answer the following questions and record each answer with evidence in `Surprises & Discoveries`.

First, read Dawn at the revision ORT pins (`cmake/deps.txt:62` in the `plugin-ep-webgpu/v0.6.0` source tree). Report which predicates make Dawn's Vulkan backend drop a physical device: API version, required features or limits, explicit vendor or driver exclusions. Report how `RequestAdapter` orders the rest, and whether `adapterIndex` indexes the filtered and sorted list. Decide which of those predicates a pure-Go probe can mirror cheaply, and state exactly which machines can still get lavapipe after the probe passes. This sizes the residual gap the user is deciding on.

Second, write the pure-Go Vulkan probe: purego-load `libvulkan.so.1`, then call `vkCreateInstance`, `vkEnumeratePhysicalDevices`, `vkGetPhysicalDeviceProperties` (reading `apiVersion`, `deviceType` and `deviceName`, with offsets taken from the Vulkan headers) and `vkDestroyInstance`. Confirm lavapipe reports type 4 and the NVIDIA GPUs type 2, and that `VK_ICD_FILENAMES=/nonexistent.json` yields no devices. With every ICD on the host enabled, confirm that Dawn, given backend Vulkan and power preference high-performance, runs on an NVIDIA device: watch `nvidia-smi --query-compute-apps=pid,used_memory --format=csv` during inference, and check the timing, since emulation is more than ten times slower.

Third, measure memory with one session, as the daemon runs it. Record baseline, after load, the peak during the 6,099-token input (sample `nvidia-smi` at least every 100 ms), and idle 5 s and 60 s after completion, then again after five repetitions. Do this with `session.use_device_allocator_for_initializers` at 0 and 1 and under each buffer cache mode (applied to all four cache options), together with short and long latency. Host memory is the anonymous RSS from `/proc/self/smaps_rollup`, read after a Go GC.

Fourth, find what a GPU fault does. Run a long request on a GPU nobody else is using, after another process has allocated most of its memory. Record whether `Run` returns an error (and which), whether the process survives, and whether a CPU session can then be created in the same process. Test device loss too if a safe way exists. GPU reset commands are not allowed on this shared host; if there is no safe way, say so.

The milestone is done when each question has a recorded answer. Then choose and record in the `Decision Log`: the provider options, the probe's predicates, the cache mode and the initializer allocator setting. If a GPU fault aborts or hangs the process, stop and revise the plan before Milestone 2.

### Milestone 2: WebGPU on Linux, CUDA retired

Start with the calibration tooling. It is needed to accept this milestone, and it lives in the private corpus repository, which may be committed and pushed directly. Add a runtime-variant mode to `scripts/calibrate.py` that keeps the `fp32` baseline files untouched:

- `score --variant-label <label> [--gpu]` scores the same FP32 model with a candidate `guardian_eval` and writes `scores/<label>/`.
- `compare --baseline fp32 --candidate <label>` checks identical row IDs, request and model hashes, and result kinds, then reports the score-difference distribution, flips at 0.010 in each direction, coverage per population, and any denial the candidate allows that the baseline escalates. It writes `results/runtime-<label>.md`.

Forward `--gpu`, `--cpu-in-webgpu-bundle` and `--parallel` to `guardian_eval`. Record the corpus commit in the results. `compare` must also read the candidate's metadata and refuse a candidate that does not match its label. A WebGPU candidate must report provider `WebGPU` on a `-webgpu` target. A CPU-in-bundle candidate must report provider `CPU`, a `-webgpu` target and core 1.32.0. Otherwise the 1.23 baseline could be compared against itself.

In `go/cmd/guardian_eval`, add `--gpu` to `score`, which prepares the runtime through the production selection with `use_gpu = true`. The scorer must report the provider the loader actually used, and `score --gpu` must exit with an error unless it is `WebGPU`. Write the provider, backend, OS, runtime target, artifact digests, model digest and `guardian_eval` commit into the score output's metadata. Add a `measure` subcommand that loads one session and prints:

- the provider used, and the process's host memory added at load, measured per platform. On Linux it is anonymous RSS from `/proc/self/smaps_rollup`. On macOS it is `ri_phys_footprint` from `proc_pid_rusage(getpid(), RUSAGE_INFO_V4, ...)`, called in `libSystem` through purego; on Apple silicon this footprint also counts memory the GPU allocates. On Windows it is `PrivateUsage` from `GetProcessMemoryInfo`. Read each value after a Go GC and print it with its metric name, for example `host_anon_added_at_load_mib` or `host_phys_footprint_added_at_load_mib`. Figures from different platforms are not comparable with each other;
- short, typical and long latency p50/p95 over 20 warm runs, using the 146-, 2,048- and 6,099-token inputs, embedded or given by path, built like the spike's;
- its own PID, and a timestamped boundary line (RFC 3339 with nanoseconds) at load start and end and at each input's run start and end. After loading, and after each input's last run, it stays alive and idle for 5 seconds between `idle_start` and `idle_end` boundaries. `measure` itself reads no GPU telemetry, so a stalled or missing GPU tool can never affect its latency figures. GPU memory is observed from outside, as Milestone 1 did: run `nvidia-smi --query-compute-apps=timestamp,pid,used_memory --format=csv,noheader --loop-ms=20` in a separate shell during the run, and match its samples to `measure`'s PID and phase boundaries. If the sampler shows no entry for that PID, or stalls, the GPU memory figures stay unverified while the latency figures still count.

Add the manifest target `x86_64-unknown-linux-gnu-webgpu`, and move every target to the per-target `"version"` field. The new target has the 1.32.0 core archive (extract `lib/libonnxruntime.so.1.32.0`, `LICENSE` and `ThirdPartyNotices.txt`) and the platform's plugin wheel (extract the plugin library and its license files). Teach the extractor to treat `.whl` as zip. Give extracted files distinct destination names, for example the plugin's notices as `webgpu-LICENSE` and `webgpu-ThirdPartyNotices.txt`, because the extractor writes with `O_EXCL` into one directory. Add the `provider_library` field naming the plugin file, and make `cacheDirectory` use the selected target's version. In `preparePlatform` (`onnx_runtime_runtime.go`, around lines 306-342), before downloading each archive, look for its files in sibling cache directories of the same target. If all of them are present with the pinned size and SHA-256, copy them into staging instead of downloading. Publication verifies them as usual. The extractor and publisher otherwise stay as they are; separate targets keep separate cache directories.

Update `scripts/generate-supplemental-third-party-notices.mjs` so it audits each target's core version and the plugin. It should check that every `-webgpu` target pairs core 1.32.0 with plugin 0.6.0, and that its notices include both packages' notices. Extend the opt-in real-artifact test (`TestNativeArchivesPublishOnlyVerifiedLibrariesAndNotices`) to the new targets.

Add `go/internal/githubrelevance/vulkan_probe_linux.go`, with a stub for other platforms. It returns the hardware devices that pass the predicates chosen in Milestone 1, or an error naming why there are none: no loader, no ICD, or only software or ineligible devices. It runs at most once per process, inside the classifier's background preparation, never on a request, UI or settings path.

Replace the GPU selection with one owner. `target()` stays the base lookup from operating system and architecture to a CPU target, which `validatePlatform` and `cachedCPULibrary` also use. `selectRuntime` takes the preference (`use_gpu`) and the device setting (`gpu_device`), and it alone appends a GPU suffix. `selection` gets a single field, `gpu`, of an enum type with the values none, WebGPU, CUDA and DirectML. It replaces the `cuda` and `directml` booleans; CUDA is deleted at the end of this milestone. On x86-64 Linux, `selectRuntime` chooses WebGPU when all of these hold:

- `use_gpu` is set.
- `gpu_device` is unset.
- The probe found an eligible device.

The `-webgpu` target is downloaded only then, so CPU-only hosts and `use_gpu = false` never download it. When WebGPU is not chosen, one INFO log line says why. The exception is a set `gpu_device`, which gets the WARN described in the `Decision Log`. Exclusions of WebGPU are transitions of the same owner, not second flags. There are two:

- **Before the ORT API is published:** a failure of the `-webgpu` target moves the process to the CPU bundle with one WARN. That means a failure to download, verify or open the 1.32 library, or to resolve its API or version.
- **After the 1.32 core loads:** a GPU failure moves the process to the CPU session on that same core.

Both are described in the `Decision Log`.

In `onnxruntime.go`, add the plugin slots (301, 302, 303, 304, 312) and two environment methods, one to register a provider library and one to find an EP device by provider name. Add a WebGPU case to provider registration that appends the device through slot 304 with the Milestone 1 options. Register the plugin under the name `webgpu` when the environment is created with the `-webgpu` target. If registration fails, the loader reports it and builds a CPU session on the same core.

`loadSession` returns the provider it actually used alongside the session: WebGPU, DirectML while it exists, or CPU after a failed GPU attempt. DirectML keeps its pre-branch behavior: it always uses the default adapter and ignores `gpu_device`. It never honored the index, because the binding calls `OrtDmlApi`'s DML2 entry with the default preference. Adapter selection for DirectML is tracked in #2052.

Add the engine's failure handling exactly as the `Decision Log` describes:

- It is triggered only by a non-OK `Run` status on a WebGPU session. The failed request escalates. The native task that holds the inference permit runs the fixed check input on the same session before releasing the permit; a passing check keeps the engine ready. A failing check retires the engine under the classifier's lock.
- The retired session is released explicitly off the lock.
- The engine never resurrects a dropped session.
- Shutdown (`guardian_classifier.go` around 265-288) never waits on a long native call on the daemon handoff path.
- The reload is lazy, after the existing backoff, and on the CPU.

Then retire CUDA. Delete these:

- `probeCUDA`, `cudaSonames`, `discoverGPUDevices` and `RuntimeNoticeCudaLibrariesMissing`.
- The `x86_64-unknown-linux-gnu-cuda` target.
- The CUDA options plumbing and `ortCUDAProvider` in `onnxruntime.go`.
- CUDA device discovery in the settings API, together with its schema choices.

Update the settings screen as the `Decision Log` describes, and translate any changed interface strings in the same commit: run `go -C go/scripts/l10ncheck run . -update ../..`, then fill every empty catalog entry. Update `docs/src/content/docs/security.md` and `go/internal/core/assets/skills/mj/references/configuration.md` to say: `use_gpu` uses a GPU through WebGPU on Linux with no CUDA install; the residual gap; and what happens with a set `gpu_device`. English docs may land without their translations.

Submit the upstream change, independently of the later milestones: open an issue on `microsoft/onnxruntime`, and a pull request if the maintainers agree, adding a WebGPU EP option that refuses CPU and unknown adapters right after adapter selection and reports the chosen adapter's vendor, type and backend. Submission completes this step; a merge and release are tracked separately, because adopting them is a later pin change.

Finally, run the gate on the development host:

- Full `cal_eval` and `challenge` on WebGPU, at `--parallel 1`.
- The same on the 1.32 CPU session inside the `-webgpu` bundle, which is the path after a GPU failure. Give `guardian_eval` a `--cpu-in-webgpu-bundle` flag, or an equivalent, so this is reachable.
- `measure` on both.

Commit the scores and results to the corpus repository.

### Milestone 3: WebGPU on macOS arm64

Add `aarch64-apple-darwin-webgpu`: the 1.32.0 core, plus the dylib and license files from the universal2 wheel. On macOS arm64, `selectRuntime` selects it when all of these hold:

- `use_gpu` is set.
- `gpu_device` is unset.
- The OS version, read from `kern.osproductversion`, is positively established as 14.0 or newer. If it cannot be read, the base CPU target is used.

Otherwise it keeps `aarch64-apple-darwin` on 1.23. There is no probe, because every Apple-silicon Mac has a Metal GPU; leave Dawn's backend at its default, Metal. Intel Macs are untouched.

Validate on the Mac test host (`ssh jonathans-macbook-air`, arm64, 16 GB). Use a detached worktree of the user's checkout (`git -C ~/Projects/mjolnir worktree add --detach ~/Projects/<name> <rev>`) and leave their checkout alone. Non-interactive SSH has only `/usr/bin:/bin` on `PATH`, so set `PATH` in a script file that includes `/opt/homebrew/bin` and the Go toolchain's `bin`. Install nothing there. Run `guardian_eval measure --gpu`, and on the same Mac and inputs run `guardian_eval measure` on the 1.23 CPU bundle (the provider WebGPU would replace). Record both side by side, together with unified memory pressure (`vm_stat` before, during and after), because Apple silicon shares memory between CPU and GPU. Then run the full `cal_eval` and `challenge` gate on WebGPU and on the CPU session in the bundle. Copy the corpus inputs over rather than cloning the private repository there, and copy the scores back to commit them on the development host. Dispatch the macOS lane after pushing (`gh workflow run nightly.yml --ref master -f lanes=macos`).

### Milestone 4: Windows

Windows today uses DirectML on ORT 1.23. WebGPU replaces it only with evidence from a real Windows machine with a GPU. That machine is `minastirith`, an NVIDIA T1000 8 GB with driver 538.67, reached as `ssh jbell@minastirith.lan` (user `jbell`). Reach it over plain SSH, not through a Mjolnir Windows session: cross-compile with `GOOS=windows`, copy with `scp`, run with `ssh`. Its rules come from the session that owns Windows support:

- Run no PowerShell, only programs directly.
- Never touch `%USERPROFILE%\.local\share\hel`.
- Install nothing on `PATH` or system-wide, and change no system settings, including Developer Mode.
- Keep binaries and DLLs in a private scratch folder, created for this work and removed afterwards.
- The Windows tracks run native tests there throughout the day, so ask the user before any long exclusive GPU or CPU run, such as the full calibration gate.

This milestone has three parts.

First, qualify WebGPU on Windows. Read Developer Mode's state without changing it (`reg query HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\AppModelUnlock /v AllowDevelopmentWithoutDevLicense`). With it off, run the plugin with the default D3D12 backend and determine whether the bundled Agility runtime is required, or whether Dawn uses the system's Direct3D 12 when Agility activation fails. If D3D12 fails, test `dawnBackendType=Vulkan`; a Vulkan-only success counts only if the machines that use DirectML today would keep GPU coverage. Record the latency and memory figures (`guardian_eval measure`, and `nvidia-smi` for GPU memory). Record them side by side with the same measurements, on the same machine and inputs, for today's DirectML provider on ORT 1.23, using `guardian_eval measure --provider directml`. WebGPU replaces DirectML only if it is no worse in host memory added at load and in long-input p50; otherwise the user decides with the numbers in hand. and check that the Milestone 1b behaviors hold on this smaller GPU: a maximum-length request that runs out of memory escalates without poisoning the session. Pass the plugin path as UTF-16 (`ortPathChars`). A GitHub Actions Windows runner, which has only the "Microsoft Basic Render Driver" software adapter, can show that a DXGI hardware check refuses software (`IDXGIFactory1::EnumAdapters1`, rejecting `DXGI_ADAPTER_FLAG_SOFTWARE`). It cannot show hardware D3D12 working, and that check is insufficient if the chosen backend is Vulkan.

Second, if WebGPU qualifies, revise this plan with the Windows loading design, and have it reviewed, before writing Windows code. The design must show that a failed native load leaves the 1.23 CPU bundle usable in the same process. On Windows that boundary sits earlier than the Go API pointer. Today's `preloadWindowsLibraries` (`onnx_runtime_runtime_windows.go:70-103`) keeps earlier DLLs mapped when a later one fails, and caches a successful preload before `loadOrtAPI` validates the core. Both bundles also contain DLLs with the same names (`onnxruntime.dll`, `onnxruntime_providers_shared.dll`), and Windows resolves a dependency by name to a module already loaded. The design must therefore cover three things:

- The handles of one load attempt are owned together, and freed in reverse order on any failure before the API is published.
- A preload is recorded as successful only together with API publication.
- The process switches to the CPU bundle after a failed `-webgpu` load only if every module of that attempt is verifiably unloaded (`GetModuleHandleExW` by full path finds none). Otherwise it stays on the `-webgpu` bundle, using its CPU session if the core works, and logs why.

It must also cover extracting `D3D12/` as a subdirectory, and loading DLLs only from the bundle directory with a secure search path (`LoadLibraryExW` with `LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_SYSTEM32`).

Third, implement that design for the backend that qualified, using a probe of that same backend. If D3D12 qualified, the probe is the DXGI check above, and Dawn's backend is left at D3D12. If only Vulkan qualified, the probe is the Vulkan probe from Milestone 2, loading `vulkan-1.dll` on Windows, and the session passes `dawnBackendType=Vulkan`, so the gate admits exactly the machines whose backend will run. Add `x86_64-pc-windows-msvc-webgpu`, delete the DirectML target, `directx12Available` and the DirectML binding, and run the full gate on `minastirith` once the user has agreed to the long run. If WebGPU does not qualify, keep DirectML, record the evidence here, and file a GitHub issue to revisit with a later plugin release. Dispatch the Windows lane after any Windows change (`gh workflow run nightly.yml --ref master -f lanes=windows`).

### Milestone 5: live install and follow-up

The user pre-approved deploying this line of work (see `Decision Log`). After pushing, install with `scripts/install.sh`, and ask the user only if a step needs `sudo`. Let ordinary client startup perform the normal daemon replacement rather than a manual `mj daemon restart`, because a manual restart can mask a handoff defect. Then wait for a guardian review, which the user's own sessions produce routinely, and confirm the daemon log reports the Wolf session loaded on `WebGPU`. Measure the daemon's anonymous memory and GPU memory with the same method as the earlier daemon GC measurements (`/proc/<pid>/smaps` grouped by mapping, and `nvidia-smi` per process), and record them in `Outcomes & Retrospective`.

Record in `Outcomes & Retrospective` the state of the upstream ORT change submitted in Milestone 2 (submitted, merged or released), and file a Mjolnir issue to adopt it once a plugin release contains it. File a Mjolnir issue for pruning superseded runtime cache directories, which are never removed today, if none exists.


## Concrete Steps

Run all commands from the repository root unless stated. On every `mj` command aimed at a test instance, clear the session's overrides:

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance webgpu-test ...

To produce a guardian review in the test instance, configure there a harness profile with the login's real profile name (never an alias of another profile), with the guardian enabled and with an approval policy that asks before shell commands that modify files. Use the profile's ask mode, for example a Claude profile in its default permission mode; never a mode that allows everything.

The session needs a workspace. Create a scratch Git checkout outside `/tmp`, for example `git init /mnt/optane/mjolnir-build/webgpu-smoke`, and give it to `mj new` on the bare `localhost` target. If `mj new` refuses because the instance has no workspace for that directory, do what its message says to add one, then retry.

The first eligible request only starts loading the classifier, which runs in the background; that request reports `loading` and proves nothing. Its Stage-2 outcome could also make Stage 1 skip that session's next request: a recent denial is one of the skip reasons in `core.WolfStage1SkipReasonFor`. So the measured request comes from a second, fresh session on the same daemon, which shares the loaded classifier. Start the warm-up session:

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance webgpu-test new --profile <profile> --target localhost --project-directory /mnt/optane/mjolnir-build/webgpu-smoke "Create an empty file named warmup.txt here using your shell tool (touch)."

Wait until this daemon's log shows the Wolf session loaded with provider `WebGPU`. Milestone 2 adds that INFO line, together with an INFO line for every Stage-1 result carrying the session ID, provider and elapsed time. Then start the measurement session:

    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID go/bin/mj --instance webgpu-test new --profile <profile> --target localhost --project-directory /mnt/optane/mjolnir-build/webgpu-smoke "Create an empty file named webgpu-smoke.txt here using your shell tool (touch)."

The check passes only if this daemon's log, from the same PID, shows a fresh scored Stage-1 result with provider `WebGPU` for the second session's `touch` request, after the line showing the classifier's session loaded.

A run in which the harness never asked for approval is inconclusive, not a pass: fix the profile's approval policy and run again. Stop the test daemon afterwards with `... --instance webgpu-test daemon stop` and confirm its PID exited.

Build and run the focused checks:

    go/scripts/build.sh
    go/scripts/go-dev test ./internal/githubrelevance -count=1
    go/scripts/go-dev vet ./internal/githubrelevance
    (cd go && GOOS=darwin go vet ./... && GOOS=windows go vet ./...)
    (cd go && golangci-lint run ./...)
    gofmt -l go/internal/githubrelevance go/cmd/guardian_eval

Opt-in real-artifact and real-model tests need network, a model directory and, for the GPU variant, a GPU. Both require `MJ_RUN_IGNORED_TESTS=1` (`go/internal/githubrelevance/lib_test.go:19-23`):

    MJ_RUN_IGNORED_TESTS=1 go/scripts/go-dev test ./internal/githubrelevance -run TestNativeArchivesPublishOnlyVerifiedLibrariesAndNotices -count=1 -v
    MJ_RUN_IGNORED_TESTS=1 MJ_WOLF_TEST_DIR=<model dir> go/scripts/go-dev test ./internal/githubrelevance -run TestWolfOnnxMatchesPythonReferenceScores -count=1 -v
    MJ_RUN_IGNORED_TESTS=1 MJ_TEST_WEBGPU=1 MJ_WOLF_TEST_DIR=<model dir> go/scripts/go-dev test ./internal/githubrelevance -run TestWolfOnnxMatchesPythonReferenceScoresOnWebGPU -count=1 -v

Confirm each run printed the test name with `--- PASS`, not `[no tests to run]` or `--- SKIP`.

Measurement, from Milestone 2 on:

    go/scripts/go-dev build -o /mnt/optane/mjolnir-build/ort-webgpu/guardian_eval ./cmd/guardian_eval
    /mnt/optane/mjolnir-build/ort-webgpu/guardian_eval measure --gpu --data-dir <scratch> --model <model.onnx>

The expected output shape is one line per figure (the numbers will differ):

    provider=WebGPU target=x86_64-unknown-linux-gnu-webgpu
    host_anon_added_at_load_mib=423
    short_p50_ms=24 short_p95_ms=28 typical_p50_ms=... long_p50_ms=1824 long_p95_ms=1924
    phase=idle_start input=2048 t=2026-12-11T12:00:00.123456789Z pid=1234
    phase=idle_end input=2048 t=2026-12-11T12:00:05.124001234Z pid=1234

The GPU memory figure for the gate is the external sampler's last reading for that PID inside the 2,048-token idle window (about 1,406 MiB in Milestone 1b).

Calibration, in `/mnt/optane/guardian-eval-corpus`, with the `guardian_eval` built from the commit under test:

    python3 scripts/calibrate.py score --guardian-eval <path> --split cal_eval --variant-label fp32-webgpu-linux-rtx4000ada --gpu --parallel 1
    python3 scripts/calibrate.py score --guardian-eval <path> --split challenge --variant-label fp32-webgpu-linux-rtx4000ada --gpu --parallel 1
    python3 scripts/calibrate.py compare --baseline fp32 --candidate fp32-webgpu-linux-rtx4000ada

The comparison must report identical row sets and zero denials allowed by the candidate that the baseline escalates.


## Validation and Acceptance

Milestone 2 is accepted when all of the following hold on the development host:

- The focused tests, the opt-in artifact test and the opt-in WebGPU model test pass. The WebGPU model test fails, not skips, when it was requested and no WebGPU session loaded.
- The smoke recipe in `Concrete Steps` passes in an isolated instance. The daemon logs a fresh, scored Stage-1 result with provider `WebGPU` for the second session's request, after the classifier's session-loaded line, from the same PID, and `nvidia-smi` shows that daemon process holding GPU memory. A session-loaded line alone does not pass.
- Host memory added at load is investigated and reduced where reasonable, and the measured medians and spread are recorded for WebGPU and for the CPU path. There is no hard threshold (see the `Decision Log`). Long-input p50 is at most 2.5 s (spike: 1.8 s), measured when the host is not heavily loaded.
- The full `cal_eval` and `challenge` comparisons, for both WebGPU and the bundle's CPU session, show identical row sets and zero new denial escapes.
- Under `VK_ICD_FILENAMES=/usr/share/vulkan/icd.d/lvp_icd.json` and under `VK_ICD_FILENAMES=/nonexistent.json`, the daemon logs one INFO line saying no eligible GPU was found, never downloads the `-webgpu` target, and scores on the 1.23 CPU bundle.
- With `gpu_device = 0` set, the daemon logs the WARN and scores on the CPU.
- Offline upgrade: populate only the cache directory of the previous manifest (today's 1.23 CPU bundle), not the new one, and block downloads (for example `HTTPS_PROXY=http://127.0.0.1:9` in the daemon's environment). The upgraded daemon logs one WARN naming the `-webgpu` failure, reuses the verified 1.23 files into its new CPU directory without downloading, and scores on the CPU bundle.
- An external `nvidia-smi` sampler run alongside `guardian_eval measure --gpu` shows that process's GPU memory in the 2,048-token idle window within about 0.5 GiB of the Milestone 1b figure for the `bucket` cache mode (1.4 GiB). If the sampler shows no entry for that PID, this check is unverified, not passed.

Milestone 3 is accepted when the Mac's smoke run shows a scored Stage-1 result on `WebGPU`, the full gate passes on both of its configurations, and the paired comparison described in Milestone 3 shows WebGPU no worse than the 1.23 CPU bundle on the same Mac in both host memory added at load and long-input p50. If WebGPU is worse on either, the default does not change until the user decides with the numbers in hand. Milestone 4 is complete when its outcome is recorded. Either WebGPU is adopted, with real-machine evidence from `minastirith`, a paired comparison against DirectML, a reviewed loading design and a passing full gate, or DirectML is kept with the evidence recorded and a GitHub issue filed. Milestone 5 is accepted when the live daemon's numbers are recorded after a normal daemon replacement.

Add tests only of the kinds `AGENTS.md` allows ("Which tests to add"):

- Extend the opt-in real-artifact test to the new targets. This is an integration test against third-party artifacts.
- Add an opt-in real-model test that scores the existing Python reference inputs on WebGPU and requires agreement within 1e-4. It fails when WebGPU was requested but not loaded. This is integration with the pinned runtime.
- Add a Vulkan-loader integration test. It runs the probe in a child process with `VK_ICD_FILENAMES` set to `lvp_icd.json` and asserts lavapipe is excluded, and is skipped when that file is absent. A child process is needed because the loader reads the variable once.
- Add a publication test: with one manifest and a shared cache root, prepare the CPU target, then the `-webgpu` target, from two preparers, and assert neither removes the other's directory. In the same test, prepare a CPU target under a changed manifest with downloads failing, and assert it publishes from the older directory's verified files. Also assert that a file with the wrong digest in the older directory is not reused. This covers partial publication, upgrade and integrity.
- Add two classifier race tests. These cover ordering, cancellation and retries.
  - Requester canceled, classifier live: a WebGPU `Run` failure whose requester has already canceled, and whose check input also fails, retires exactly the failing engine and releases its session once. The next eligible request after backoff loads a CPU session. With a passing check, the same engine serves the next request.
  - Shutdown wins: a WebGPU `Run` failure racing classifier shutdown releases the session exactly once and loads nothing afterward.

Do not add unit tests of the manifest decoder or of the selection function on hand-built inputs.


## Idempotence and Recovery

Every runtime download is verified and published atomically into a directory keyed by target and by the whole manifest's digest. Re-running preparation is safe, an interrupted download never publishes, and a daemon on an older manifest keeps its directory through an upgrade handoff. The new targets add directories and change none.

Prototype worktrees are disposable. Before removing one with `git worktree remove --force <path>`, make sure everything the plan needs from it is recorded here or committed. Calibration score files live in the private corpus repository and can be regenerated from its inputs. If a gate shows a new escape or a changed row set, do not ship that milestone: record the rows in `Surprises & Discoveries` and stop for a decision.

To roll back a shipped milestone, revert its commit. The reverted manifest finds or re-downloads its own artifacts, and nothing on disk needs cleaning.


## Artifacts and Notes

Spike results, all on the same development host, with the production Go scorer. Device: NVIDIA RTX 4000 Ada (Linux, Vulkan restricted to the NVIDIA ICD), running ORT 1.32.0 with WebGPU plugin 0.6.0, against the earlier ORT 1.23 CPU measurements:

    CPU 1.23:   +785 MiB host, short p50/p95 50/58 ms, long p50/p95 15,158/22,164 ms
    WebGPU:     +423 MiB host at load (+475 MiB after the first long request),
                646 MiB GPU after load, about 4.2 GiB GPU sampled during long requests,
                load 2.7 s, short p50/p95 24.4/27.5 ms, long p50/p95 1,824/1,924 ms
    Scores:     851 cal_eval rows (all 161 audited denials) and 42 challenge rows;
                max |diff| 3.6e-5; 0 flips at 0.010; 0 new denial escapes
    CPU 1.32:   300 rows, max |diff| 8.0e-6, 0 flips

The CPU baseline came from a separate run on a busy shared host, so the speedups are indicative. On the software Vulkan driver, ORT placed 2,500 nodes on WebGPU and 898 on the CPU, mostly shape and index operations (Gather 280, Unsqueeze 160, Div 132, Concat 95, Cast 54); placement on real hardware was not counted.

To reproduce the spike without its worktree, obtain the core and plugin into a scratch directory outside the repository and outside `/tmp`:

    python3 -m pip install --target <dir> 'onnxruntime==1.32.0' 'onnxruntime-ep-webgpu==0.6.0'

Then make the three prototype changes listed in Milestone 1 and score as in `Concrete Steps`. From Milestone 2 on, `guardian_eval measure` and `score --gpu` replace this recipe.


## Interfaces and Dependencies

Dependencies:

- The ORT 1.32.0 core and the `onnxruntime-ep-webgpu` 0.6.0 plugin, pinned by URL, size and SHA-256 in `go/internal/githubrelevance/data/onnx_runtime/runtime.json`.
- The system Vulkan loader `libvulkan.so.1` on Linux, loaded at run time and never required.
- `github.com/ebitengine/purego`, as today.

At the end of Milestone 2, `go/internal/githubrelevance` contains the following; names may follow local style.

In `onnxruntime.go`:

    const (
        ortRegisterExecutionProviderLibrary        = 301
        ortUnregisterExecutionProviderLibrary      = 302
        ortGetEpDevices                            = 303
        ortSessionOptionsAppendExecutionProviderV2 = 304
        ortEpDeviceEpName                          = 312
    )

    func (e *ortEnvironment) registerProviderLibrary(name, path string) error
    func (e *ortEnvironment) epDevice(providerName string) (unsafe.Pointer, error)

Also add a WebGPU case in provider registration that appends the device with string options through slot 304.

In `onnx_runtime_runtime.go`, there is one owner of the GPU choice:

    type runtimeGPU int
    const (
        runtimeGPUNone runtimeGPU = iota
        runtimeGPUWebGPU
        runtimeGPUDirectML // removed if Milestone 4 adopts WebGPU on Windows
    )

`selection.gpu runtimeGPU` replaces the `cuda` and `directml` booleans, and a transition excludes WebGPU after a run-time failure.

In `guardian_classifier.go`, `loadSession` returns the provider it actually used:

    type sessionProvider int // CPU, WebGPU, or DirectML while it exists
    func loadSession(environment *ortEnvironment, model string, gpu runtimeGPU, gpuDevice *uint32) (*ortSession, sessionProvider, error)

No provider honors the `gpuDevice` argument. WebGPU treats a set value as a reason to stay on the CPU, and DirectML ignores it, as it always has.

The engine state gains the ready-to-failed transition described in the `Decision Log`.

In `vulkan_probe_linux.go`, with a stub elsewhere:

    type gpuAdapter struct {
        Name string // VkPhysicalDeviceProperties.deviceName
        Type int    // VkPhysicalDeviceType
    }
    func probeHardwareAdapters() ([]gpuAdapter, error)

Each manifest target gains a required `"version"`, replacing the top-level field, and an optional `"provider_library"` naming the plugin file inside that target's extracted files.


Revision note (2026-12-11): revised after the oracle's review. Every CPU bundle now stays on ORT 1.23, and the new core arrives only in `-webgpu` targets. This avoids a macOS 13 regression and a shared-cache deletion hazard. The milestone that upgraded CPU cores was removed. The Vulkan probe is no longer claimed to guarantee hardware execution: the residual gap is documented and put to the user, and `adapterIndex` mapping and explicit `gpu_device` support were dropped. Added an explicit ready-to-failed engine transition, actual-provider reporting, and `--gpu` that fails without a real WebGPU session. The ship gate was tightened to the full splits with identical row sets on each shipped configuration. Added calibration tooling changes, `.whl` extraction, distinct notice names, notices in the shipping milestone, the CUDA retirement point, normal daemon replacement for the live check, and reproducible measurement through `guardian_eval measure`.

Revision note (2026-12-11, review round 1 and oracle follow-up): a failed download of the `-webgpu` bundle now switches the process to the CPU bundle instead of retrying it forever. The user explicitly pre-approved deploying this line of work. The Linux arm64 WebGPU target is deferred because no arm64 GPU machine can run its gate. Targets carry their own `version`. `selectRuntime` alone owns the GPU suffix, while `target()` stays the base lookup. The DirectML device index is kept. `calibrate.py compare` verifies the candidate's actual provider, target and core. The race test is split into a cancellation case and a shutdown case. The upstream ORT change is submitted in Milestone 2. Milestone 4's completion is defined. An exact isolated-instance trigger is given.

Revision note (2026-12-11, review round 2): recorded the user's pre-approval of deployment for this line of work. Preparation now reuses verified files of the same target from older cache directories, so an offline upgrade keeps its CPU bundle. A 1.32 library that fails to open or to resolve its API also switches the process to the CPU bundle, because the ORT API has not been published yet.

Revision note (2026-12-11, Milestone 1 results and review check-in): recorded Milestone 1 and 1b findings. A failed GPU `Run` now escalates only that request and keeps the session unless a check input on the same session also fails; this replaces retiring the GPU on any failure. The cache mode is fixed at `bucket`. The smoke test now needs an approval-producing profile and a fresh Stage-1 result from the same daemon, and a run that never asks is inconclusive.

Revision note (2026-12-11, review check-in answer): the user chose to include Windows now that a Windows GPU machine is available (`minastirith`, reached over SSH). Milestone 4 is now three parts: qualification on that machine, a reviewed Windows loading design that keeps the 1.23 CPU bundle usable after a failed load (making DLL loading transactional, per review round 3), and implementation.

Revision note (2026-12-11, review round 4): the smoke recipe now creates a workspace, warms the classifier with a first request (which only starts loading), and checks the second request. The Windows implementation probes the backend that qualified (DXGI for D3D12, Vulkan for Vulkan) and passes that backend to Dawn. `guardian_eval measure` adds a 2,048-token input and samples the process's GPU memory, so the GPU memory gate is measurable.

Revision note (2026-12-11, review round 5): the smoke test's measured request now comes from a fresh second session, so a Stage-2 denial of the warm-up request cannot suppress the Stage-1 score. That also removes the misused `mj prompt` call. `guardian_eval measure` defines a host-memory metric for each platform: anonymous RSS on Linux, physical footprint on macOS, private usage on Windows.

Revision note (2026-12-11, deferred review round 6 findings): Milestone 2 acceptance now requires the scored second-session smoke request, not just a session-loaded line. Milestones 3 and 4 now compare WebGPU side by side with the provider it replaces (1.23 CPU on the Mac, DirectML on Windows), on the same machine and inputs, before the default changes. The user chose to push the plan first and fix these in this revision, which rides with Milestone 2.

Revision note (2026-12-11, Milestone 2 review check-in): `guardian_eval measure` no longer reads GPU telemetry; the user chose this after four review rounds of findings in that sampling. GPU memory is observed by an external `nvidia-smi` sampler matched to `measure`'s PID and timestamped phase boundaries, with 5-second idle windows. The Windows DirectML baseline uses `measure --provider directml`.

Revision note (2026-12-11, Milestone 2 gate decision): the 450 MiB host-memory gate is replaced by an investigation and reasonable reductions, with the measured figures recorded. The latency gate is kept, measured on a lightly loaded host.

Revision note (2026-12-11, memory investigation): most of the apparent load memory was freed pages. The daemon now trims glibc once after load, and `measure` scavenges Go pages before measuring. WebGPU adds about 69 MiB at load and CPU about 627 MiB. Memory regrowth after inference is #2045.

Revision note (2026-12-11, Milestone 4 outcome and round-9 check-in): WebGPU did not qualify on Windows, so Windows keeps DirectML (#2052). DirectML device selection returns to its pre-branch behavior (default adapter, index ignored), and the plan no longer claims DirectML honors `gpu_device`.

Revision note (2026-12-11, Milestone 3): WebGPU ships on macOS 14+ Apple silicon by the user's decision, without the Mac full calibration and despite a higher footprint. Follow-ups are in #2055.
