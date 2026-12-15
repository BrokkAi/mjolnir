# Use the AWS SDK for Mjolnir's AWS operations

This living document follows .agents/PLANS.md.

## Purpose / Big Picture

A controller with AWS credentials and OpenSSH should be able to run mj ec2, replace an interrupted Spot host, and save and restore keep files without an installed aws executable. Amazon Bedrock sessions must still get only their selected identity. Mjolnir should delegate signing, endpoint resolution and service protocols to the AWS SDK for Go v2.

## Progress

- [x] (2026-12-15 03:59Z) Inventoried API calls and protocol fixtures and added the SDK modules to go/go.mod.
- [x] (2026-12-15 04:08Z) Replace host identity lookup, STS role assumption and doctor checks.
- [x] (2026-12-15 04:10Z) Migrate EC2 operations, recovery, grants, both S3 clients and metadata.
- [x] (2026-12-15 04:10Z) Exercise SDK calls against isolated services and update documentation.
- [x] (2026-12-15 04:16Z) Finish integrated race, build, and lint checks.
- [x] (2026-12-15 15:42Z) Review and publish. The full migration passed review and reached origin/master at 87c00aecd.

## Surprises & Discoveries

The controller selects a different environment per Bedrock profile. Changing global environment variables during a request would let concurrent requests see each other's settings. The Nitro host cache is a second S3 signer with a separate identity requirement.

The S3 v1.119.0 decoder lost the first version and delete marker when a listing interleaved version and marker elements. TestKeepS3SDKDeletesVersionsAndMarkers observed just three of five entries. The identical test and the full controller S3 selection passed with v1.114.3.

## Decision Log

On 2026-12-15 Codex chose to use the SDK in a private invocation of mj for the profile-specific Bedrock environment. The existing subprocess boundary isolates that environment. Ordinary cloud operations use the SDK directly. Profiles that include credential_process resolve credentials in the same isolated helper because the SDK connects the provider’s stderr to the process running it. Mjolnir captures both streams and only returns the credentials or a safe diagnostic. The host cache must use the host instance role alone. Keep the Spot warning probe on the remote host via SSH because controller-local metadata describes a different machine. User scripts and examples of operator commands are outside this product change.

On 2026-12-15 Codex pinned service/s3 at v1.114.3. This keeps deletion complete without maintaining an XML parser. The regression test guards future updates. SDK requests in cleanup also share executor cancellation through core.CommandExecutorContext, adapting the existing worker download mechanism.

On 2026-12-15 Codex kept the SDK profile boundary. The AWS CLI can reuse a private cache of assumed roles. The daemon cannot request a fresh MFA token through a terminal, and the credential helper uses stdin and stdout for JSON. Report profiles that require an interactive MFA prompt and explain how to retain the same profile and identity using a provider that supplies credentials unattended. Never silently switch identities.

On 2026-12-15 Codex retained the AWS CLI default of 60 seconds of read inactivity using the SDK HTTP transport. EC2 ingress calls use the Move or migration context. Cancelling a Move must still allow rollback of its temporary rules. The daemon owns startup reconciliation until shutdown.

On 2026-12-15 the owner selected a focused fix for the third review. Set a default STS region before loading credentials in the isolated helper so nested roles get a signing region. Leave EC2 region selection unchanged. At batch start, ask the SDK to renew cached credentials with less than two minutes left before applying the existing 30-second signing margin. Disable automatic retries for CreateMultipartUpload so an uncertain result preserves the existing cleanup request.

On 2026-12-15 Codex placed the Nitro role’s startup probe and S3 client behind one SDK credentials cache. The SDK caps the expiration it reports and applies backoff on failed refreshes. S3 decides whether the previous credentials remain usable. EC2 mutation handling now checks the service and operation of a direct refusal before changing an uncertain launch or retrying without a cache role.

On 2026-12-15 the owner chose the sixth review's two fixes. Require the SDK's service response before classifying a refusal or a missing bucket, since a credential endpoint can return its own error code without an inner operation. Only profiles with an external credential process use a cancellable cache around the private helper. The caller starting a refresh owns that subprocess. If it cancels, a waiting caller can take over with its own context. This preserves reuse without letting an abandoned helper delay the next request.

On 2026-12-15 Codex made prepared destination cleanup independent of Move cancellation while preserving its worker permit, command timeouts and daemon shutdown. The SDK controls refresh timing for the read-only Nitro build cache. It refreshes early, but when metadata is unavailable near expiry the next attempt can wait 60–90 seconds. A rejected token produces a visible S3 error. A local expiry check would drop usable credentials because the SDK caps the reported lifetime at one hour.

On 2026-12-15 Codex consolidated the ownership check after an uncertain or duplicate temporary ingress authorization. It now runs with the same client as revocation so Move cancellation cannot prevent cleanup of an observed Mjolnir rule. An external rule stays external. If the rule is still invisible, the existing durable reconciliation states apply.

On 2026-12-15 the owner chose a fresh 15-second deadline for each ingress cleanup call. Direct Move uses the existing shutdown-aware cleanup executor for both rule lookup and removal, including credential resolution. The timer starts when the call starts. An ordinary Move cancellation leaves cleanup running, and daemon shutdown can interrupt it. A timed-out rule stays recorded for reconciliation.

The controller can remove the SSH materials while EC2 releases the temporary rule between the two hosts. The transfer waits for both cleanup paths before returning. Ownership verification must finish before revocation, and the two SSH removals share an executor.

On 2026-12-15 Codex separated the credential profile's region from the S3 bucket's region. Keep operations load the role chain with the profile and environment settings used by the credential helper. The S3 client applies the bucket region to its copy of the loaded config. Discovering a cross-region bucket therefore cannot change the STS endpoint on a later restore or cleanup.

On 2026-12-15 Codex added a per-operation SDK interceptor for the six keep operations that require a result document. The SDK treats EOF before the first XML element as success. An empty listing or deletion response could therefore clear a cleanup record while its objects still existed. Check the expected root with Smithy and let the SDK decode the full response. A valid empty result still succeeds.

On 2026-12-15 the owner chose the SDK termination waiter for rollback of previously saved Move destinations. The old daemon cleanup deadline of 15 seconds coincided with the SDK's minimum interval between polls. In an isolated test, the first poll saw an instance shutting down, then the deadline expired before confirmation. Let the same SDK waiter as ordinary EC2 destruction handle polling and its ten-minute budget. Preserve daemon shutdown cancellation throughout the wait. The initial lookup and termination request retain their separate cleanup deadlines. A slow status request can use more than 15 seconds of the wait.

Following the same preference for SDK facilities, use its read timeout and standard retry policy for idempotent Nitro S3 cache reads. Keep the existing 30-second inactivity limit and direct connections with no redirects. A transient failure may take longer to report. A lost response to an address allocation or multipart creation still requires reconciliation because another attempt could create a duplicate resource.

The pinned EC2 SDK preserves an explicitly empty inventory as a non-nil slice. An empty HTTP success or a response missing the inventory leaves it nil. On 2026-12-15 Codex restored the pre-migration requirement for explicit inventory before allocating or discarding ownership. Validate each page before combining results and share security group lookup between Move and provisioning. This uses the SDK's typed results throughout.

On 2026-12-15 Codex moved the 15-second Move grant cleanup deadline into the two SDK client operations that inspect and remove rules. Previously the live transfer installed a wrapper and startup reconciliation missed it. Recovery inherits daemon cancellation and live cleanup keeps its shutdown-only executor. Independent groups now reconcile concurrently so an unavailable profile cannot strand the other groups on every retry. One group still verifies each rule before revoking it. Startup prunes stale users once before admission and uses the same live reconciliation during retries.

## Outcomes & Retrospective

The final build and focused controller, daemon, CLI and Nitro checks passed, including race tests for parallel security group recovery, cancellation during rollback, S3 retries and cleanup ownership. Lint, sumcheck, localization checks and cross-platform vet passed. GitHub queued the macOS, Linux and Windows runs for the published commit. No live installation or AWS drill was performed.

The daemon Move cleanup and stopped-session purge tests now use local SDK endpoints. Cancellation during prepared destination rollback passed under the race detector, as did the replacement and superseded Move scenarios. A separate isolated Nitro test let credentials expire, failed the metadata refresh and observed an S3 ExpiredToken error. A later read succeeded with new credentials after SDK backoff. The run took 77 seconds.

The CLI, daemon, targets, setup, worker staging, credential sync, controller and Nitro cache fixtures exercised the SDK without live AWS calls. Both binaries include SDK code because the Linux worker runs the Nitro proxy. Matched stripped builds at a7782e4 on linux/amd64 measured 90,477,536 bytes for mj and 38,076,679 for mj-worker. The initial SDK build measured 97,268,704 and 39,923,975 bytes respectively. An isolated smoke test with an empty PATH, fixture credentials and a local AWS endpoint verified EC2 listing, credential resolution and STS identity with the built executable. The controller race suite, lint, sumcheck and Linux, macOS and Windows vet passed. A local HTTP fixture accepted the EC2 request and withheld its response headers. With one attempt the built CLI failed in 60.2 seconds. No live cloud resources were used.

## Context and Orientation

The Go program lives under go/. The controller in mj provisions hosts, the remote mj-worker runs sessions, and the relay connects them. A presigned URL authorizes a single file transfer without sending the signing credentials to a worker. STS is the AWS identity service. EC2 manages instances, IAM manages roles, and SSM provides image parameters. A lost reply after a successful allocation is indistinguishable from a failed call, so the saved operation identifiers, tags and pending markers remain authoritative.

## Plan of Work

First replace aws configure and sts calls in go/internal/targets/aws_credentials.go and aws_assume_role.go with SDK config and STS, including the probe in go/internal/setup/doctor_harness.go. Check isolated profiles and role denial in the targets and setup tests.

Next replace the command builder in go/internal/controller/ec2_aws.go with typed clients. Migrate ec2_create.go, ec2_address.go, ec2_destroy.go, ec2_spot_confirm.go and their daemon and CLI callers together. Preserve client tokens, exactly one allocation attempt, paged results and waiter cancellation. Convert the grant, move and recovery paths under go/internal/controller and termination in go/internal/targets/targets_cleanup.go. Exercise actual SDK requests via HTTP fixtures instead of an aws executable.

Replace go/internal/core/s3_sigv4.go with SDK requests in go/internal/controller alongside ec2_keep_s3.go. Preserve the existing URL-only relay, manifest, expected account checks and version cleanup. Replace the host cache signer in go/internal/microvm/mbx_proxy_s3.go and metadata lookup in mbx_cache_imds.go with SDK S3 and EC2 instance metadata clients. Verify against local fake services without AWS access or billable work. Refresh docs and catalogs.

## Concrete Steps

From the repository root run the following after integration.

    go -C go mod tidy
    go/scripts/go-dev test ./internal/{targets,setup,controller,cli,daemon,microvm} -run 'AWS|Aws|Ec2|EC2|KeepS3|Mbx|MBX|Imds|IMDS|Bedrock|Migrate'
    go -C go/scripts/l10ncheck run . ../..
    (cd go && golangci-lint run ./...)
    go/scripts/build.sh

## Validation and Acceptance

Expect each package to print ok and lint to find zero issues. Check that CLI fixtures launch and destroy simulated instances, an ambiguous address allocation does not start a second allocation, Spot recovery checks identity, denied roles stay denied, and multipart uploads can be restored using the same worker protocol. Compare stripped sizes with go build -trimpath -ldflags='-s -w' in go/ against ./cmd/mj and ./cmd/mj-worker using separate -o paths under bin/.

## Idempotence and Recovery

These checks use temporary records and fake endpoints. Repeat failed checks after correcting fixtures or code. No store, relay, or AWS resource migration is required. Never replay an uncertain allocation as a test against live resources.

## Artifacts and Notes

The current operation records and keep manifests must remain readable. Preserve the SSH and worker interfaces.

## Interfaces and Dependencies

Use targets.LoadAWSConfig(ctx context.Context, profile *string, region string) (aws.Config, error) for ordinary SDK configuration. Use github.com/aws/aws-sdk-go-v2 service clients for EC2, S3, IAM, SSM and STS and github.com/aws/smithy-go structured errors to identify operation and service failure. Keep per-service retries appropriate to each operation.

Initial plan written 2026-12-15 for the product-wide migration.

Updated 2026-12-15 after the integration tests to record the S3 pin, cancellation boundary and matched build baseline.
