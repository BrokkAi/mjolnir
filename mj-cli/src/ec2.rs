//! Persistent AWS hosts are ordinary SSH machines running rootless Podman.
//! AWS tags own cloud inventory; the local record owns keys and recovery after
//! an interrupted create. No daemon or dashboard waits on this provisioning.

use std::fs;
use std::path::{Path, PathBuf};
use std::process::{Command, Output};
use std::time::Duration;

use anyhow::{Context, Result, bail, ensure};
use base64::Engine;
use clap::{Args, Subcommand, ValueEnum};
use mj_core::config::{
    Config, ContainerTemplate, Machine, MachineId, SshConnection, TargetBuildCache, TargetTemplate,
    config_path, mbx_s3_location, validate_id,
};
use mj_core::subprocess::run_with_input;
use mj_core::targets::{CommandExecutor, ProcessExecutor, SshTrafficClass};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

const MANAGER: &str = "mj-ec2";
const NVME_CACHE_DIRECTORY: &str = "/mnt/nvme/mbx";
const EBS_CACHE_DIRECTORY: &str = "/mnt/ebs/mbx";
const PODMAN_OS_DISK_GIB: u32 = 16;
const PODMAN_DATA_DEVICE: &str = "/dev/sdf";

#[derive(Debug, Args)]
pub(crate) struct Ec2Args {
    #[command(subcommand)]
    command: Ec2Command,
}

#[derive(Debug, Subcommand)]
enum Ec2Command {
    /// Launch a host (Ubuntu with rootless Podman, or Amazon Linux with Nitro
    /// Sandboxes) and add an SSH machine/target.
    /// Charges continue until you stop or destroy the VM.
    Create(Box<CreateArgs>),
    /// List mj-managed VMs and unfinished local provisioning operations.
    List(ListArgs),
    /// Terminate a managed VM and delete its disks, sessions, keys, and target.
    /// Also cleans up an interrupted create; accepts its operation ID.
    Destroy(DestroyArgs),
    /// Re-apply mj's host tuning (kernel limits) to an existing managed host,
    /// so hosts made before a tuning change do not need to be recreated.
    Tune(TuneArgs),
}

#[derive(Clone, Debug, Default, Args)]
struct AwsArgs {
    /// AWS region. Omitted uses the saved host's region or the AWS default.
    #[arg(long)]
    region: Option<String>,
    /// AWS CLI credential profile (independent of an mj harness profile).
    #[arg(long)]
    aws_profile: Option<String>,
}

#[derive(Debug, Args)]
struct CreateArgs {
    /// Instance types in preference order (comma-separated). Also accepts --type.
    #[arg(
        value_delimiter = ',',
        required_unless_present = "types",
        conflicts_with = "types"
    )]
    instance_type: Vec<String>,
    /// Instance types in preference order; repeat or separate with commas.
    #[arg(
        long = "type",
        value_delimiter = ',',
        required_unless_present = "instance_type"
    )]
    types: Vec<String>,
    /// Host runtime to install. Nitro hosts run workloads in isolated microVMs.
    #[arg(long, value_enum, default_value_t = Ec2Runtime::Podman)]
    runtime: Ec2Runtime,
    /// Default CPU count for each session container.
    #[arg(long, value_parser = clap::value_parser!(u32).range(1..))]
    cpus: u32,
    /// Default memory in GiB for each session container.
    #[arg(long, value_parser = clap::value_parser!(u32).range(1..))]
    memory_gib: u32,
    /// Read-only S3 build cache for Nitro sandboxes, as s3://bucket/prefix.
    #[arg(long)]
    mbx_remote: Option<String>,
    /// Region of the S3 bucket. Defaults to the Nitro host's region.
    #[arg(long)]
    mbx_remote_region: Option<String>,
    /// Zones in preference order; repeat or separate with commas.
    /// Listed regions without explicit zones try all available ordinary zones.
    #[arg(long, value_delimiter = ',', required_unless_present = "region")]
    zone: Vec<String>,
    /// Regions in preference order; repeat or separate with commas.
    /// Omitted infers regions from --zone. Tries regions, then types, then zones.
    #[arg(long, value_delimiter = ',')]
    region: Vec<String>,
    /// AWS CLI credential profile (independent of an mj harness profile).
    #[arg(long)]
    aws_profile: Option<String>,
    /// Machine and target name. Omitted generates a unique name.
    #[arg(long)]
    name: Option<String>,
    /// Public subnet in the selected zone. Omitted uses its default subnet.
    #[arg(long)]
    subnet: Option<String>,
    /// Allowed SSH source CIDR. Omitted discovers this controller's public IPv4.
    #[arg(long)]
    ssh_cidr: Option<String>,
    /// Encrypted gp3 data disk size in GiB (Podman adds a 16 GiB OS root disk); separate from local SSDs.
    #[arg(long, default_value_t = 200)]
    disk_gib: u32,
    /// EBS gp3 throughput in MiB/s for the `--disk-gib` volume. Omitted uses the AWS default.
    #[arg(long)]
    disk_mbps: Option<u32>,
    /// EBS gp3 provisioned IOPS for the `--disk-gib` volume. Omitted uses the AWS default.
    #[arg(long)]
    disk_iops: Option<u32>,
    /// Require local NVMe storage (used automatically when available).
    /// ZFS/lz4 holds Podman and mbx; stop/start clears this storage.
    #[arg(long)]
    zfs_cache: bool,
    /// Request a one-time Spot instance, terminated on interruption.
    #[arg(long)]
    spot: bool,
    /// Maximum Spot price in USD per hour. Omitted caps at the On-Demand price.
    #[arg(long, requires = "spot")]
    spot_max_price: Option<String>,
    /// Print the created host as JSON. Progress still goes to stderr.
    #[arg(long)]
    json: bool,
}

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq, ValueEnum)]
enum Ec2Runtime {
    #[default]
    Podman,
    Nitro,
}

impl Ec2Runtime {
    fn label(self) -> &'static str {
        match self {
            Self::Podman => "Podman",
            Self::Nitro => "Nitro sandbox",
        }
    }
}

#[derive(Debug, Args)]
struct ListArgs {
    #[command(flatten)]
    aws: AwsArgs,
    /// Print the inventory as JSON.
    #[arg(long)]
    json: bool,
}

#[derive(Debug, Args)]
struct DestroyArgs {
    /// Forget an uncertain local operation and its keys, or one whose acknowledged
    /// instance EC2 did not list (checked by ID first), without deleting AWS resources.
    #[arg(long)]
    forget_uncertain: bool,
    /// Managed target name, EC2 instance ID, or interrupted create operation ID.
    host: String,
    #[command(flatten)]
    aws: AwsArgs,
}

#[derive(Debug, Args)]
struct TuneArgs {
    /// Machine name from the create that made the host.
    host: String,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
struct Record {
    operation: String,
    target: String,
    region: String,
    account: String,
    #[serde(default)]
    aws_profile: Option<String>,
    #[serde(default)]
    instance_id: Option<String>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    spot: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    launch_uncertain: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    spot_request_resolved: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    spot_request_id: Option<String>,
    // Termination is durable even after EC2 stops listing the instance.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    instance_terminated: bool,
    // EC2 did not list the acknowledged instance ID on a destroy attempt.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    instance_missing: bool,
    // This build acknowledged the launch that saved `instance_id`, so an empty
    // inventory can be its post-launch consistency window. Older records and
    // discovered hosts default to false: an older record's launch predates
    // this check, and a discovered host has no local record to retain.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    launch_acknowledged: bool,
    #[serde(default)]
    state: RecordState,
    #[serde(default)]
    attempts: Vec<Attempt>,
}

#[derive(Clone, Copy, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
enum RecordState {
    Preparing,
    // Older records may already own resources even without a saved instance ID.
    #[default]
    Active,
    CleanedUp,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
struct Attempt {
    region: String,
    zone: Option<String>,
    instance_type: Option<String>,
    outcome: String,
    reason: Option<String>,
}

#[derive(Debug)]
struct AwsFailure {
    service: String,
    operation: String,
    code: Option<String>,
    message: String,
}

impl std::fmt::Display for AwsFailure {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            formatter,
            "aws {} {}: {}",
            self.service, self.operation, self.message
        )
    }
}

impl std::error::Error for AwsFailure {}

#[derive(Debug)]
struct PlacementUnavailable(String);

impl std::fmt::Display for PlacementUnavailable {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.0)
    }
}

impl std::error::Error for PlacementUnavailable {}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Refusal {
    Placement,
    InstanceType,
    Region,
}

fn definitive_launch_rejection(error: &anyhow::Error) -> bool {
    let Some(failure) = error.downcast_ref::<AwsFailure>() else {
        return false;
    };
    failure.service == "ec2"
        && failure.operation == "run-instances"
        && failure.code.as_deref().is_some_and(|code| {
            matches!(
                code,
                "UnauthorizedOperation"
                    | "AuthFailure"
                    | "AccessDenied"
                    | "AccessDeniedException"
                    | "InvalidParameterValue"
                    | "InvalidParameterCombination"
                    | "MissingParameter"
                    | "InvalidAMIID.NotFound"
                    | "InvalidSubnetID.NotFound"
                    | "InvalidGroup.NotFound"
                    | "InvalidKeyPair.NotFound"
                    | "OptInRequired"
            )
        })
}

fn refusal(error: &anyhow::Error, spot: bool) -> Option<Refusal> {
    if error.is::<PlacementUnavailable>() {
        return Some(Refusal::Placement);
    }
    let failure = error.downcast_ref::<AwsFailure>()?;
    if failure.service != "ec2" {
        return None;
    }
    match failure.code.as_deref()? {
        "OptInRequired" => Some(Refusal::Region),
        "VcpuLimitExceeded" | "InstanceLimitExceeded" if failure.operation == "run-instances" => {
            Some(if spot {
                Refusal::InstanceType
            } else {
                Refusal::Region
            })
        }
        "MaxSpotInstanceCountExceeded" if spot && failure.operation == "run-instances" => {
            Some(Refusal::InstanceType)
        }
        // SpotMaxPriceTooLow is absent on purpose: AWS leaves that request
        // open, so it may still launch and the launch stays uncertain.
        "InsufficientInstanceCapacity"
        | "InsufficientInstanceCapacityException"
        | "UnfulfillableCapacity"
        | "UnfulfillableCapacityException"
        | "CapacityNotAvailable"
        | "capacity-not-available"
        | "unfulfillable"
            if failure.operation == "run-instances" =>
        {
            Some(Refusal::Placement)
        }
        "Unsupported" | "InvalidParameterValue" if failure.operation == "run-instances" => {
            let message = failure.message.to_ascii_lowercase();
            (message.contains("instance type")
                && (message.contains("availability zone") || message.contains("region")))
            .then_some(Refusal::Placement)
        }
        _ => None,
    }
}

impl Record {
    fn matches_selector(&self, host: &str) -> bool {
        self.target == host || self.operation == host || self.instance_id.as_deref() == Some(host)
    }

    fn directory(&self, root: &Path) -> Result<PathBuf> {
        ensure!(
            self.operation.len() == 32 && self.operation.bytes().all(|b| b.is_ascii_hexdigit()),
            "invalid managed EC2 operation ID {:?}",
            self.operation
        );
        Ok(root.join(&self.operation))
    }

    fn save(&self, root: &Path) -> Result<()> {
        mj_core::config::atomic_write(
            &self.directory(root)?.join("resources.json"),
            &serde_json::to_vec_pretty(self)?,
        )
    }
}

struct Cloud {
    options: AwsArgs,
    program: PathBuf,
}

impl Cloud {
    fn new(options: AwsArgs) -> Self {
        Self {
            options,
            program: "aws".into(),
        }
    }

    fn call(&self, service: &str, operation: &[&str], request: Value) -> Result<Value> {
        let mut command = Command::new(&self.program);
        command.args([
            "--no-cli-pager",
            "--output",
            "json",
            "--cli-binary-format",
            "base64",
        ]);
        if let Some(region) = &self.options.region {
            command.args(["--region", region]);
        }
        if let Some(profile) = &self.options.aws_profile {
            command.args(["--profile", profile]);
        }
        command
            .arg(service)
            .args(operation)
            .arg("--cli-input-json")
            .arg(request.to_string());
        let output = run_with_input(&mut command, &[])
            .with_context(|| format!("aws {service} {}", operation.join(" ")))?;
        if !output.status.success() {
            let message = format!(
                "{}{}",
                String::from_utf8_lossy(&output.stdout),
                String::from_utf8_lossy(&output.stderr)
            );
            // The AWS CLI's service-error format is stable; an unrecognized
            // response (including a lost acknowledgement) never permits retry.
            let code = String::from_utf8_lossy(&output.stderr)
                .split_once("An error occurred (")
                .and_then(|(_, rest)| rest.split_once(") when calling "))
                .map(|(code, _)| code.to_owned());
            return Err(AwsFailure {
                service: service.into(),
                operation: operation.join(" "),
                code,
                message: format!("{}: {}", output.status, message.trim()),
            }
            .into());
        }
        if output.stdout.iter().all(u8::is_ascii_whitespace) {
            return Ok(Value::Null);
        }
        serde_json::from_slice(&output.stdout).context("decode AWS CLI JSON response")
    }

    fn ec2(&self, operation: &str, request: Value) -> Result<Value> {
        self.call("ec2", &[operation], request)
    }

    fn instances(&self) -> Result<Vec<Value>> {
        let response = self.ec2(
            "describe-instances",
            json!({"Filters": managed_filters(None)}),
        )?;
        let reservations = response["Reservations"]
            .as_array()
            .context("AWS returned no Reservations")?;
        let mut instances = Vec::new();
        for reservation in reservations {
            instances.extend(
                reservation["Instances"]
                    .as_array()
                    .context("AWS returned no Instances")?
                    .iter()
                    .cloned(),
            );
        }
        Ok(instances)
    }
}

fn checked(command: &mut Command, input: &[u8]) -> Result<Output> {
    let output = run_with_input(command, input)?;
    ensure!(
        output.status.success(),
        "{} exited with {}: {}{}",
        command.get_program().to_string_lossy(),
        output.status,
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );
    Ok(output)
}

fn tag(value: &Value, key: &str) -> Option<String> {
    value["Tags"]
        .as_array()?
        .iter()
        .find(|tag| tag["Key"] == key)?["Value"]
        .as_str()
        .map(str::to_owned)
}

fn managed_filters(operation: Option<&str>) -> Vec<Value> {
    let mut filters = vec![json!({"Name":"tag:mj:managed-by","Values":[MANAGER]})];
    if let Some(operation) = operation {
        filters.push(json!({"Name":"tag:mj:operation","Values":[operation]}));
    }
    filters
}

fn tags(record: &Record, resource: &str) -> Value {
    json!({"ResourceType":resource,"Tags":[
        {"Key":"mj:managed-by","Value":MANAGER},
        {"Key":"mj:operation","Value":record.operation},
        {"Key":"mj:target","Value":record.target},
        {"Key":"Name","Value":record.target}
    ]})
}

fn records(root: &Path) -> Result<Vec<Record>> {
    if !root.exists() {
        return Ok(Vec::new());
    }
    let mut records = Vec::new();
    for entry in fs::read_dir(root)? {
        let path = entry?.path().join("resources.json");
        if path.is_file() {
            let record: Record = serde_json::from_slice(&fs::read(&path)?)
                .with_context(|| format!("read {}", path.display()))?;
            ensure!(
                record.directory(root)?.join("resources.json") == path,
                "EC2 record has mismatched operation ID"
            );
            records.push(record);
        }
    }
    Ok(records)
}

pub(crate) async fn run(args: Ec2Args) -> Result<()> {
    mj_core::runtime::spawn_blocking(move || {
        let root = mj_core::ec2_records::ec2_records_dir();
        match args.command {
            Ec2Command::Create(args) => create(*args, &root),
            Ec2Command::List(args) => list(args, &root),
            Ec2Command::Destroy(args) => destroy(args, &root),
            Ec2Command::Tune(args) => tune(args),
        }
    })
    .await
    .context("EC2 provisioning task failed")?
}

fn region_for_zone(zone: &str) -> Result<String> {
    // Also handles GovCloud and Local Zones such as us-west-2-lax-1a.
    let parts: Vec<_> = zone.split('-').collect();
    let end = parts
        .iter()
        .position(|part| part.chars().next().is_some_and(|c| c.is_ascii_digit()))
        .context("cannot infer region from --zone")?;
    let number = parts[end].trim_end_matches(|c: char| c.is_ascii_alphabetic());
    Ok(format!("{}-{number}", parts[..end].join("-")))
}

fn new_record(
    target: &str,
    region: &str,
    profile: &Option<String>,
    attempts: &[Attempt],
) -> Result<Record> {
    let mut random = [0u8; 16];
    getrandom::fill(&mut random).map_err(|e| anyhow::anyhow!("generate EC2 operation ID: {e}"))?;
    Ok(Record {
        operation: mj_core::hex::lower_hex(random),
        target: target.into(),
        region: region.into(),
        account: String::new(),
        aws_profile: profile.clone(),
        instance_id: None,
        spot: false,
        launch_uncertain: false,
        spot_request_resolved: false,
        spot_request_id: None,
        instance_terminated: false,
        instance_missing: false,
        launch_acknowledged: false,
        state: RecordState::Preparing,
        attempts: attempts.to_vec(),
    })
}

fn save_attempt(record: &Record, root: &Path) -> Result<()> {
    let directory = record.directory(root)?;
    fs::create_dir_all(&directory)?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(&directory, fs::Permissions::from_mode(0o700))?;
    }
    record.save(root)?;
    // A completed cleanup owns no keys or cloud resources. Supersede its
    // history only after the replacement has been saved under the target lock.
    for old in records(root)? {
        if old.target == record.target
            && old.operation != record.operation
            && old.state == RecordState::CleanedUp
        {
            fs::remove_dir_all(old.directory(root)?)?;
        }
    }
    Ok(())
}

fn regions_and_zones(args: &CreateArgs) -> Result<Vec<(String, Vec<String>)>> {
    let mut locations: Vec<(String, Vec<String>)> = Vec::new();
    for region in &args.region {
        if !locations.iter().any(|(name, _)| name == region) {
            locations.push((region.clone(), Vec::new()));
        }
    }
    for zone in &args.zone {
        let region = region_for_zone(zone)?;
        if !args.region.is_empty() {
            ensure!(
                args.region.contains(&region),
                "zone {zone} is outside the requested regions"
            );
        }
        let index = match locations.iter().position(|(name, _)| name == &region) {
            Some(index) => index,
            None => {
                locations.push((region, Vec::new()));
                locations.len() - 1
            }
        };
        if !locations[index].1.contains(zone) {
            locations[index].1.push(zone.clone());
        }
    }
    ensure!(!locations.is_empty(), "pass --zone or --region");
    if args.subnet.is_some() {
        ensure!(
            locations.len() == 1 && locations[0].1.len() == 1,
            "--subnet requires exactly one --zone in one region"
        );
    }
    Ok(locations)
}

fn available_zones(cloud: &Cloud) -> Result<Vec<String>> {
    let response = cloud.ec2(
        "describe-availability-zones",
        json!({"Filters":[
            {"Name":"zone-type","Values":["availability-zone"]},
            {"Name":"state","Values":["available"]}
        ]}),
    )?;
    let mut zones: Vec<String> = response["AvailabilityZones"]
        .as_array()
        .context("AWS returned no AvailabilityZones")?
        .iter()
        .map(|zone| {
            zone["ZoneName"]
                .as_str()
                .map(str::to_owned)
                .context("availability zone has no name")
        })
        .collect::<Result<_>>()?;
    zones.sort();
    zones.dedup();
    ensure!(!zones.is_empty(), "AWS returned no available zones");
    Ok(zones)
}

struct Placement<'a> {
    instance_type: &'a str,
    zone: &'a str,
}

fn create(mut args: CreateArgs, root: &Path) -> Result<()> {
    if args.runtime == Ec2Runtime::Podman
        && (args.mbx_remote.is_some() || args.mbx_remote_region.is_some())
    {
        eprintln!(
            "Warning: --mbx-remote and --mbx-remote-region apply only to Nitro hosts. Ignoring them for Podman."
        );
        args.mbx_remote = None;
        args.mbx_remote_region = None;
    }
    if let Some(remote) = &args.mbx_remote {
        let (_, prefix) = mbx_s3_location(remote)?;
        ensure!(
            !prefix.contains(['*', '?']) && !prefix.contains("${"),
            "the S3 cache prefix cannot contain IAM wildcards or policy variables"
        );
    } else {
        ensure!(
            args.mbx_remote_region.is_none(),
            "--mbx-remote-region requires --mbx-remote"
        );
    }
    let locations = regions_and_zones(&args)?;
    ensure!(
        args.runtime != Ec2Runtime::Nitro || !args.zfs_cache,
        "--zfs-cache is not available for Nitro hosts"
    );
    let initial = new_record("", &locations[0].0, &args.aws_profile, &[])?;
    let target = args
        .name
        .clone()
        .unwrap_or_else(|| format!("ec2-{}", &initial.operation[..8]));
    validate_id("machine", &target)?;
    ensure!(target != "local", "local is reserved for this computer");
    fs::create_dir_all(root)?;
    // One owner serializes the entire request, including refusal cleanup.
    let mut lock = Some(lock_target(root, &target)?);
    let config = Config::load()?;
    ensure!(
        !config.machines.contains_key(target.as_str()) && !config.targets.contains_key(&target),
        "machine or target {target:?} already exists"
    );
    ensure!(
        !records(root)?
            .iter()
            .any(|record| record.target == target && record.state != RecordState::CleanedUp),
        "an earlier create for {target:?} remains; use mj ec2 list, then destroy its operation before retrying"
    );
    let types = if args.types.is_empty() {
        &args.instance_type
    } else {
        &args.types
    };
    let mut attempts = Vec::new();
    let mut lookups = CreateLookups::default();
    for (region, requested_zones) in locations {
        let cloud = Cloud::new(AwsArgs {
            region: Some(region.clone()),
            aws_profile: args.aws_profile.clone(),
        });
        let region_setup = (|| -> Result<Vec<String>> {
            ensure!(
                !cloud
                    .instances()?
                    .iter()
                    .any(
                        |instance| tag(instance, "mj:target").as_deref() == Some(&target)
                            && instance["State"]["Name"] != "terminated"
                    ),
                "managed EC2 host {target:?} already exists in {region}"
            );
            if requested_zones.is_empty() {
                available_zones(&cloud)
            } else {
                Ok(requested_zones)
            }
        })();
        let zones = match region_setup {
            Ok(zones) => zones,
            Err(error) => {
                let skip = refusal(&error, args.spot) == Some(Refusal::Region);
                attempts.push(Attempt {
                    region: region.clone(),
                    zone: None,
                    instance_type: None,
                    outcome: if skip { "skipped_region" } else { "failed" }.into(),
                    reason: Some(format!("{error:#}")),
                });
                let mut record = new_record(&target, &region, &args.aws_profile, &attempts)?;
                record.state = RecordState::CleanedUp;
                save_attempt(&record, root)?;
                report_attempts(&attempts[attempts.len() - 1..]);
                if skip {
                    continue;
                }
                return Err(error);
            }
        };
        'types: for instance_type in types {
            for zone in &zones {
                attempts.push(Attempt {
                    region: region.clone(),
                    zone: Some(zone.clone()),
                    instance_type: Some(instance_type.clone()),
                    outcome: "provisioning".into(),
                    reason: None,
                });
                let mut record = new_record(&target, &region, &args.aws_profile, &attempts)?;
                record.spot = args.spot;
                save_attempt(&record, root)?;
                eprintln!("Trying {instance_type} in {zone} ({region}).");
                let result = create_attempt(
                    &args,
                    &Placement {
                        instance_type,
                        zone,
                    },
                    &cloud,
                    &mut record,
                    root,
                    &mut lock,
                    &mut lookups,
                );
                match result {
                    Ok(mut host) => {
                        // create_attempt saves the success before releasing its lock.
                        host["attempts"] = serde_json::to_value(&record.attempts)?;
                        if args.json {
                            println!("{}", serde_json::to_string_pretty(&host)?);
                        } else {
                            println!(
                                "Created {} ({}) at {} in {} ({instance_type}, {region}).\n{} target: {}\n{}",
                                record.target,
                                text_field(&host, "instance_id"),
                                text_field(&host, "public_ip"),
                                zone,
                                args.runtime.label(),
                                record.target,
                                cleanup_command(&record)
                            );
                            report_attempts_to_stdout(&record.attempts);
                        }
                        return Ok(());
                    }
                    Err(error) => {
                        let advance = if record.instance_id.is_none() {
                            refusal(&error, args.spot)
                        } else {
                            None
                        };
                        if advance.is_some() || definitive_launch_rejection(&error) {
                            record.launch_uncertain = false;
                        }
                        let last = record.attempts.last_mut().expect("current attempt");
                        last.outcome = if advance == Some(Refusal::Region) {
                            "skipped_region"
                        } else {
                            "failed"
                        }
                        .into();
                        last.reason = Some(format!("{error:#}"));
                        record.save(root)?;
                        report_attempts(&record.attempts[record.attempts.len() - 1..]);
                        if let Some(advance) = advance {
                            if record.state == RecordState::Active {
                                cleanup_record(&cloud, &record, root).with_context(|| {
                                    format!(
                                        "refusal cleanup failed; {}; no further launches attempted",
                                        cleanup_command(&record)
                                    )
                                })?;
                            } else {
                                fs::remove_dir_all(record.directory(root)?)?;
                            }
                            record.state = RecordState::CleanedUp;
                            save_attempt(&record, root)?;
                            attempts = record.attempts;
                            if advance == Refusal::Region {
                                break 'types;
                            }
                            if advance == Refusal::InstanceType {
                                break;
                            }
                        } else {
                            return Err(error).with_context(|| {
                                format!(
                                    "provisioning resources were retained for inspection; {}",
                                    cleanup_command(&record)
                                )
                            });
                        }
                    }
                }
            }
        }
    }
    report_attempts(&attempts);
    bail!(
        "no requested EC2 placement succeeded; all refused attempts were cleaned up (history: {})",
        crate::mj_command("ec2 list")
    )
}

fn attempt_text(attempt: &Attempt) -> String {
    format!(
        "{} / {} / {}: {}{}",
        attempt.region,
        attempt.instance_type.as_deref().unwrap_or("-"),
        attempt.zone.as_deref().unwrap_or("-"),
        attempt.outcome,
        attempt
            .reason
            .as_ref()
            .map(|reason| format!(" — {reason}"))
            .unwrap_or_default()
    )
}

fn report_attempts(attempts: &[Attempt]) {
    for attempt in attempts {
        eprintln!("{}", attempt_text(attempt));
    }
}

fn report_attempts_to_stdout(attempts: &[Attempt]) {
    for attempt in attempts {
        println!("  {}", attempt_text(attempt));
    }
}

fn aws_error_code(error: &anyhow::Error, code: &str) -> bool {
    error
        .downcast_ref::<AwsFailure>()
        .is_some_and(|failure| failure.code.as_deref() == Some(code))
}

fn aws_permission_denied(error: &anyhow::Error) -> bool {
    error.downcast_ref::<AwsFailure>().is_some_and(|failure| {
        matches!(
            failure.code.as_deref(),
            Some("AccessDenied" | "AccessDeniedException" | "UnauthorizedOperation")
        )
    })
}

/// The resource, and whether this call created it.
fn get_or_create_iam(
    cloud: &Cloud,
    get: &str,
    create: &str,
    lookup: &Value,
    request: Value,
) -> Result<(Value, bool)> {
    match cloud.call("iam", &[get], lookup.clone()) {
        Err(error) if aws_error_code(&error, "NoSuchEntity") => {
            match cloud.call("iam", &[create], request) {
                // A create for another target can share this role.
                Err(error) if aws_error_code(&error, "EntityAlreadyExists") => {
                    Ok((cloud.call("iam", &[get], lookup.clone())?, false))
                }
                result => Ok((result?, true)),
            }
        }
        result => Ok((result?, false)),
    }
}

fn prepare_mbx_instance_profile(cloud: &Cloud, identity: &Value, remote: &str) -> Result<String> {
    let (bucket, prefix) = mbx_s3_location(remote)?;
    let partition = identity["Arn"]
        .as_str()
        .and_then(|arn| arn.strip_prefix("arn:")?.split_once(':'))
        .map(|(partition, _)| partition)
        .context("AWS identity has no ARN partition")?;
    let digest = mj_core::hex::lower_hex(Sha256::digest(format!("{bucket}/{prefix}")));
    let name = format!("mjolnir-nitro-mbx-{}", &digest[..8]);
    let description = format!("Mjolnir Nitro build cache scope {digest}");
    let (role, created) = get_or_create_iam(
        cloud,
        "get-role",
        "create-role",
        &json!({"RoleName": name}),
        json!({
            "RoleName": name,
            "Description": description,
            "AssumeRolePolicyDocument": json!({
                "Version": "2012-10-17",
                "Statement": [{
                    "Effect": "Allow",
                    "Principal": {"Service": "ec2.amazonaws.com"},
                    "Action": "sts:AssumeRole",
                }],
            }).to_string(),
        }),
    )?;
    // CreateRole's response omits the description, so only a role that
    // already existed is checked against it.
    ensure!(
        created || role["Role"]["Description"] == description,
        "IAM role {name} already exists for a different purpose"
    );
    let bucket_arn = format!("arn:{partition}:s3:::{bucket}");
    let object_pattern = if prefix.is_empty() {
        "*".to_owned()
    } else {
        format!("{prefix}/*")
    };
    // S3 checks bucket-level ListBucket when deciding the status of a
    // missing GetObject. A conditional list grant can turn a miss into 403.
    cloud.call(
        "iam",
        &["put-role-policy"],
        json!({
            "RoleName": name,
            "PolicyName": "mjolnir-nitro-mbx-read",
            "PolicyDocument": json!({
                "Version": "2012-10-17",
                "Statement": [
                    {"Effect": "Allow", "Action": "s3:GetObject", "Resource": format!("{bucket_arn}/{object_pattern}")},
                    {"Effect": "Allow", "Action": "s3:ListBucket", "Resource": bucket_arn},
                ],
            }).to_string(),
        }),
    )?;
    let lookup = json!({"InstanceProfileName": name});
    let (profile, _) = get_or_create_iam(
        cloud,
        "get-instance-profile",
        "create-instance-profile",
        &lookup,
        lookup.clone(),
    )?;
    match profile["InstanceProfile"]["Roles"]
        .as_array()
        .map(Vec::as_slice)
    {
        Some([]) => {
            if let Err(error) = cloud.call(
                "iam",
                &["add-role-to-instance-profile"],
                json!({"InstanceProfileName": name, "RoleName": name}),
            ) {
                // A concurrent create can have added the same role already.
                if !aws_error_code(&error, "LimitExceeded")
                    || !profile_has_role(
                        &cloud.call("iam", &["get-instance-profile"], lookup)?,
                        &name,
                    )
                {
                    return Err(error);
                }
            }
        }
        _ => ensure!(
            profile_has_role(&profile, &name),
            "IAM instance profile {name} has an unexpected role"
        ),
    }
    Ok(name)
}

fn profile_has_role(profile: &Value, name: &str) -> bool {
    matches!(
        profile["InstanceProfile"]["Roles"].as_array().map(Vec::as_slice),
        Some([role]) if role["RoleName"] == name
    )
}

fn launch_instance(
    cloud: &Cloud,
    mut request: Value,
    profile: Option<&str>,
) -> Result<(Value, bool)> {
    let Some(profile) = profile else {
        return Ok((cloud.ec2("run-instances", request)?, false));
    };
    request["IamInstanceProfile"] = json!({"Name": profile});
    let mut backoff = Duration::from_millis(250);
    loop {
        match cloud.ec2("run-instances", request.clone()) {
            Ok(instance) => return Ok((instance, true)),
            Err(error) if aws_permission_denied(&error) => {
                // A RunInstances denial can encode the missing action. Only a
                // successful launch without the profile isolates the denial.
                request
                    .as_object_mut()
                    .expect("launch request is a JSON object")
                    .remove("IamInstanceProfile");
                let instance = cloud.ec2("run-instances", request).with_context(|| {
                    format!("launch with IAM instance profile {profile} was denied: {error}")
                })?;
                eprintln!(
                    "Remote cache is off for this host. AWS denied launch with IAM instance profile {profile}. Grant iam:PassRole on the role {profile} to the EC2 provisioning identity: {error}"
                );
                return Ok((instance, false));
            }
            Err(error)
                if aws_error_code(&error, "InvalidParameterValue")
                    && error.to_string().contains("Invalid IAM Instance Profile") =>
            {
                let lookup = json!({"InstanceProfileName": profile});
                loop {
                    eprintln!(
                        "EC2 is waiting for IAM instance profile {profile} to propagate. Retrying in {backoff:?}."
                    );
                    std::thread::sleep(backoff);
                    // The AWS CLI's standard retry behavior caps backoff at 20s.
                    backoff = (backoff * 2).min(Duration::from_secs(20));
                    match cloud.call("iam", &["get-instance-profile"], lookup.clone()) {
                        Ok(observed) if profile_has_role(&observed, profile) => break,
                        Ok(observed)
                            if matches!(
                                observed["InstanceProfile"]["Roles"]
                                    .as_array()
                                    .map(Vec::as_slice),
                                Some([])
                            ) => {}
                        Ok(_) => bail!("IAM instance profile {profile} has an unexpected role"),
                        Err(error) if aws_error_code(&error, "NoSuchEntity") => {}
                        Err(error) => return Err(error),
                    }
                }
            }
            Err(error) => return Err(error),
        }
    }
}

/// Values live only for one create invocation; resources remain attempt-owned.
#[derive(Default)]
struct CreateLookups {
    aws: std::collections::HashMap<(String, String, String), Value>,
    cidr: Option<String>,
}

impl CreateLookups {
    fn call(
        &mut self,
        cloud: &Cloud,
        service: &str,
        operation: &str,
        input: Value,
    ) -> Result<Value> {
        let key = (
            cloud.options.region.clone().unwrap_or_default(),
            format!("{service}:{operation}"),
            input.to_string(),
        );
        if let Some(value) = self.aws.get(&key) {
            return Ok(value.clone());
        }
        let value = cloud.call(service, &[operation], input)?;
        self.aws.insert(key, value.clone());
        Ok(value)
    }
}

fn create_attempt(
    args: &CreateArgs,
    placement: &Placement<'_>,
    cloud: &Cloud,
    record: &mut Record,
    root: &Path,
    lock: &mut Option<mj_core::file_lock::FileLock>,
    lookups: &mut CreateLookups,
) -> Result<Value> {
    let offerings = cloud.ec2(
        "describe-instance-type-offerings",
        json!({"LocationType":"availability-zone","Filters":[
            {"Name":"instance-type","Values":[placement.instance_type]},
            {"Name":"location","Values":[placement.zone]}
        ]}),
    )?;
    if offerings["InstanceTypeOfferings"]
        .as_array()
        .context("AWS returned no InstanceTypeOfferings")?
        .is_empty()
    {
        return Err(PlacementUnavailable(format!(
            "{} is not offered in {}",
            placement.instance_type, placement.zone
        ))
        .into());
    }
    let info = lookups.call(
        cloud,
        "ec2",
        "describe-instance-types",
        json!({"InstanceTypes":[placement.instance_type]}),
    )?;
    let instance_type = info["InstanceTypes"]
        .as_array()
        .and_then(|v| v.first())
        .context("AWS returned no instance type")?;
    if args.runtime == Ec2Runtime::Nitro && instance_type["NitroEnclavesSupport"] != "supported" {
        return Err(PlacementUnavailable(format!(
            "{} does not support Nitro Enclaves",
            placement.instance_type
        ))
        .into());
    }
    let architecture = instance_type["ProcessorInfo"]["SupportedArchitectures"]
        .as_array()
        .context("instance type has no CPU architecture")?;
    let (ami_arch, platform) = if architecture.iter().any(|a| a == "x86_64") {
        ("amd64", "linux/amd64")
    } else if architecture.iter().any(|a| a == "arm64") {
        ("arm64", "linux/arm64")
    } else {
        bail!("instance type does not support Ubuntu amd64 or arm64")
    };
    let local_nvme = args.runtime == Ec2Runtime::Podman
        && instance_type["InstanceStorageInfo"]["TotalSizeInGB"]
            .as_u64()
            .is_some_and(|size| size > 0)
        && instance_type["InstanceStorageInfo"]["NvmeSupport"]
            .as_str()
            .is_some_and(|support| support != "unsupported");
    if args.zfs_cache && !local_nvme {
        return Err(PlacementUnavailable(format!(
            "{} has no local NVMe instance storage for --zfs-cache",
            placement.instance_type
        ))
        .into());
    }
    let subnet = if let Some(subnet) = &args.subnet {
        cloud.ec2("describe-subnets", json!({"SubnetIds":[subnet]}))?
    } else {
        cloud.ec2("describe-subnets", json!({"Filters":[{"Name":"availability-zone","Values":[placement.zone]},{"Name":"default-for-az","Values":["true"]}]}))?
    };
    let subnets = subnet["Subnets"]
        .as_array()
        .context("AWS returned no Subnets")?;
    if subnets.is_empty() && args.subnet.is_none() {
        return Err(PlacementUnavailable(format!(
            "{} has no default subnet; trying the next placement",
            placement.zone
        ))
        .into());
    }
    ensure!(
        subnets.len() == 1,
        "no unique default subnet in {}; pass --subnet",
        placement.zone
    );
    ensure!(
        subnets[0]["AvailabilityZone"] == placement.zone,
        "--subnet is outside --zone"
    );
    let subnet_id = subnets[0]["SubnetId"]
        .as_str()
        .context("subnet has no ID")?;
    let vpc = subnets[0]["VpcId"].as_str().context("subnet has no VPC")?;
    let ssm_arch = if ami_arch == "amd64" {
        "x86_64"
    } else {
        ami_arch
    };
    let parameter_name = match args.runtime {
        Ec2Runtime::Podman => format!(
            "/aws/service/canonical/ubuntu/server/24.04/stable/current/{ami_arch}/hvm/ebs-gp3/ami-id"
        ),
        Ec2Runtime::Nitro => {
            format!("/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-6.18-{ssm_arch}")
        }
    };
    let parameter = lookups.call(
        cloud,
        "ssm",
        "get-parameter",
        json!({"Name":parameter_name}),
    )?;
    let ami = parameter["Parameter"]["Value"]
        .as_str()
        .context("Ubuntu SSM parameter has no image ID")?;
    let root_device = if args.runtime == Ec2Runtime::Podman {
        let image = lookups.call(
            cloud,
            "ec2",
            "describe-images",
            json!({"ImageIds":[ami],"Owners":["099720109477"]}),
        )?;
        image["Images"]
            .as_array()
            .and_then(|v| v.first())
            .context("image is not published by Canonical")?["RootDeviceName"]
            .as_str()
            .context("Ubuntu image has no root device")?
            .to_owned()
    } else {
        "/dev/xvda".to_owned()
    };
    let cidr = if let Some(cidr) = &lookups.cidr {
        cidr.clone()
    } else {
        match &args.ssh_cidr {
            Some(cidr) => cidr.clone(),
            None => {
                let address = reqwest::blocking::get("https://checkip.amazonaws.com")?
                    .error_for_status()?
                    .text()?;
                let address: std::net::Ipv4Addr = address
                    .trim()
                    .parse()
                    .context("discover controller public IPv4; alternatively pass --ssh-cidr")?;
                format!("{address}/32")
            }
        }
    };
    lookups.cidr = Some(cidr.clone());
    let identity = lookups.call(cloud, "sts", "get-caller-identity", json!({}))?;
    let account = identity["Account"]
        .as_str()
        .context("AWS identity has no account ID")?
        .to_owned();
    record.account = account;
    record.state = RecordState::Active;
    record.save(root)?;
    let directory = record.directory(root)?;
    eprintln!(
        "Creating {}. Recovery/cleanup: {}",
        record.target,
        cleanup_command(record)
    );
    let key = directory.join("id_ed25519");
    checked(
        Command::new("ssh-keygen")
            .args(["-q", "-t", "ed25519", "-N", "", "-f"])
            .arg(&key),
        &[],
    )?;
    let key_name = format!("mj-ec2-{}", record.operation);
    cloud.ec2("import-key-pair", json!({"KeyName":key_name,"PublicKeyMaterial":base64::engine::general_purpose::STANDARD.encode(fs::read(directory.join("id_ed25519.pub"))?),"TagSpecifications":[tags(record,"key-pair")]}))?;
    let group = cloud.ec2("create-security-group", json!({"GroupName":key_name,"Description":format!("Mjolnir {} host {}", if args.runtime == Ec2Runtime::Nitro { "Nitro" } else { "Podman" },record.target),"VpcId":vpc,"TagSpecifications":[tags(record,"security-group")]}))?;
    let group_id = group["GroupId"]
        .as_str()
        .context("AWS returned no security group ID")?;
    cloud.ec2("authorize-security-group-ingress", json!({"GroupId":group_id,"IpPermissions":[{"IpProtocol":"tcp","FromPort":22,"ToPort":22,"IpRanges":[{"CidrIp":cidr}]}]}))?;
    let bootstrap = match args.runtime {
        Ec2Runtime::Podman => bootstrap(local_nvme),
        Ec2Runtime::Nitro => nitro_bootstrap(ami_arch),
    };
    let mut data_ebs = json!({
        "VolumeSize": args.disk_gib,
        "VolumeType": "gp3",
        "Encrypted": true,
        "DeleteOnTermination": true,
    });
    // AWS owns gp3 limits and the size/IOPS/throughput ratios, including
    // regional differences; omitted performance settings use its defaults.
    if let Some(mbps) = args.disk_mbps {
        data_ebs["Throughput"] = mbps.into();
    }
    if let Some(iops) = args.disk_iops {
        data_ebs["Iops"] = iops.into();
    }
    let block_devices = match args.runtime {
        Ec2Runtime::Podman => json!([
            {
                "DeviceName": root_device,
                "Ebs": {
                    "VolumeSize": PODMAN_OS_DISK_GIB,
                    "VolumeType": "gp3",
                    "Encrypted": true,
                    "DeleteOnTermination": true,
                },
            },
            {
                "DeviceName": PODMAN_DATA_DEVICE,
                "Ebs": data_ebs,
            },
        ]),
        Ec2Runtime::Nitro => json!([{"DeviceName": root_device, "Ebs": data_ebs}]),
    };
    let mut launch_request = json!({
        "ImageId":ami,"InstanceType":placement.instance_type,"MinCount":1,"MaxCount":1,
        "KeyName":key_name,"ClientToken":record.operation,"Placement":{"AvailabilityZone":placement.zone},
        "NetworkInterfaces":[{"DeviceIndex":0,"SubnetId":subnet_id,"Groups":[group_id],"AssociatePublicIpAddress":true,"DeleteOnTermination":true}],
        "BlockDeviceMappings":block_devices,
        "MetadataOptions":{"HttpTokens":"required","HttpEndpoint":"enabled"},
        "UserData":base64::engine::general_purpose::STANDARD.encode(bootstrap),
        "TagSpecifications":[tags(record,"instance"),tags(record,"volume")]
    });
    if args.spot {
        let mut options =
            json!({"SpotInstanceType":"one-time", "InstanceInterruptionBehavior":"terminate"});
        if let Some(price) = &args.spot_max_price {
            options["MaxPrice"] = json!(price);
        }
        launch_request["InstanceMarketOptions"] =
            json!({"MarketType":"spot", "SpotOptions":options});
        launch_request["TagSpecifications"]
            .as_array_mut()
            .unwrap()
            .push(tags(record, "spot-instances-request"));
    }
    if args.runtime == Ec2Runtime::Nitro {
        launch_request["EnclaveOptions"] = json!({"Enabled":true});
        launch_request["MetadataOptions"]["HttpPutResponseHopLimit"] = json!(1);
    }
    let profile = match args.mbx_remote.as_deref() {
        Some(remote) => match prepare_mbx_instance_profile(cloud, &identity, remote) {
            Ok(profile) => Some(profile),
            Err(error) if aws_permission_denied(&error) => {
                let failure = error
                    .downcast_ref::<AwsFailure>()
                    .expect("classified AWS permission error");
                eprintln!(
                    "Remote cache is off for this host. AWS denied IAM profile setup ({error}). Grant iam:{} to the EC2 provisioning identity.",
                    failure
                        .operation
                        .split('-')
                        .map(|part| {
                            let (first, rest) = part.split_at(1);
                            format!("{}{rest}", first.to_ascii_uppercase())
                        })
                        .collect::<String>()
                );
                None
            }
            Err(error) => return Err(error),
        },
        None => None,
    };
    record.launch_uncertain = true;
    record.save(root)?;
    let (launched, remote_enabled) = launch_instance(cloud, launch_request, profile.as_deref())?;
    let id = launched["Instances"][0]["InstanceId"]
        .as_str()
        .context("AWS launch response has no instance ID")?
        .to_owned();
    record.instance_id = Some(id.clone());
    // The launch is acknowledged by this build: until termination is confirmed,
    // an empty inventory can be its post-launch consistency window.
    record.launch_acknowledged = true;
    if args.spot {
        record.spot_request_id = launched["Instances"][0]["SpotInstanceRequestId"]
            .as_str()
            .map(str::to_owned);
    }
    record.launch_uncertain = args.spot && record.spot_request_id.is_none();
    record.save(root)?;
    ensure!(
        !record.launch_uncertain,
        "AWS launch response omitted the Spot request ID; retain the operation for recovery"
    );
    eprintln!("Launched {id}; waiting for EC2 running state and cloud-init.");
    cloud.call(
        "ec2",
        &["wait", "instance-running"],
        json!({"InstanceIds":[id]}),
    )?;
    let live = cloud.ec2("describe-instances", json!({"InstanceIds":[id]}))?;
    let host = live["Reservations"][0]["Instances"][0]["PublicIpAddress"]
        .as_str()
        .context("instance has no public IPv4; use a public subnet")?;
    let ssh = if args.runtime == Ec2Runtime::Nitro {
        connection_for_user(record, root, host, "ec2-user")?
    } else {
        connection(record, root, host)?
    };
    mj_controller::controller::wait_for_ec2_ssh(
        &mj_controller::targets::ProcessExecutor,
        &(&ssh).into(),
    )?;
    // A failed bootstrap reports its own log rather than a later symptom.
    const CLOUD_INIT_WAIT: &str = "cloud-init status --wait; status=$?; if [ \"$status\" -ne 0 ]; then sudo -n tail -100 /var/log/cloud-init-output.log >&2; exit \"$status\"; fi";
    let verify_command = if args.runtime == Ec2Runtime::Nitro {
        // The bootstrap puts the enclave memory pool on the kernel command
        // line; it takes effect at the next boot. The reboot is issued here,
        // not by the bootstrap, so the wait can tell the new boot from the
        // old one instead of racing the shutdown.
        let output = execute_ssh(
            &ssh,
            &format!("{CLOUD_INIT_WAIT}; cat /proc/sys/kernel/random/boot_id"),
            &[],
        )?;
        let stdout = String::from_utf8_lossy(&output.stdout);
        let boot_id = stdout
            .lines()
            .last()
            .map(str::trim)
            .filter(|id| !id.is_empty())
            .context("the host did not report its boot ID")?;
        execute_ssh(&ssh, "sudo systemctl --no-block reboot", &[])?;
        eprintln!("Rebooting {id} to reserve the Nitro Enclaves memory pool.");
        mj_controller::controller::wait_for_ec2_reboot(
            &mj_controller::targets::ProcessExecutor,
            &(&ssh).into(),
            boot_id,
        )?;
        "set -eu; version=$(uname -r | cut -d- -f1); printf '%s\\n' \"$version\" | awk -F. '{ if (($1*1000000+$2*1000+$3) < (6*1000000+18*1000+51)) exit 1 }' || { echo 'Nitro host kernel must be at least 6.18.51' >&2; exit 1; }; sudo dmesg | grep -F 'nitro_enclaves: CMA pool' || { echo 'Nitro Enclaves CMA pool was not initialized' >&2; exit 1; }".to_owned()
    } else {
        format!(
            "{CLOUD_INIT_WAIT}; podman info --format '{{{{.Host.Security.Rootless}}}}:{{{{.Store.GraphDriverName}}}}'"
        )
    };
    let output = execute_ssh(&ssh, &verify_command, &[])?;
    if args.runtime == Ec2Runtime::Podman {
        ensure!(
            String::from_utf8_lossy(&output.stdout)
                .lines()
                .any(|line| line.trim() == "true:overlay"),
            "Podman did not report rootless overlay operation"
        );
    }
    // Attach the persistent address after cloud-init's package downloads
    // finish: associating an EIP replaces the auto-assigned public IPv4 and
    // drops in-flight outbound connections from apt-get/dnf.
    let address = cloud.ec2(
        "allocate-address",
        json!({
            "Domain":"vpc", "TagSpecifications":[tags(record,"elastic-ip")]
        }),
    )?;
    let allocation = address["AllocationId"]
        .as_str()
        .context("AWS returned no Elastic IP allocation ID")?;
    let host = address["PublicIp"]
        .as_str()
        .context("AWS returned no Elastic IP address")?;
    cloud.ec2(
        "associate-address",
        json!({"InstanceId":id,"AllocationId":allocation}),
    )?;
    let ssh = if args.runtime == Ec2Runtime::Nitro {
        connection_for_user(record, root, host, "ec2-user")?
    } else {
        connection(record, root, host)?
    };
    mj_controller::controller::wait_for_ec2_ssh(
        &mj_controller::targets::ProcessExecutor,
        &(&ssh).into(),
    )?;
    let cache = (args.runtime == Ec2Runtime::Podman)
        .then(|| TargetBuildCache {
            directory: Some(
                if local_nvme {
                    NVME_CACHE_DIRECTORY
                } else {
                    EBS_CACHE_DIRECTORY
                }
                .into(),
            ),
            ..Default::default()
        })
        .or_else(|| {
            remote_enabled.then(|| TargetBuildCache {
                remote: args.mbx_remote.clone(),
                remote_region: args.mbx_remote_region.clone(),
                ..Default::default()
            })
        });
    let machine = Machine::Ssh {
        ssh: ssh.clone(),
        workspace_prefix: mj_core::config::DEFAULT_WORKSPACE_PREFIX.into(),
        build_cache: cache,
    };
    if args.runtime == Ec2Runtime::Podman {
        eprintln!("Installing mj's pinned mbx on the new host.");
        mj_controller::controller::install_mbx(&machine, &mj_controller::targets::ProcessExecutor)?;
    }
    let image = mj_core::config::DEFAULT_SESSION_IMAGE;
    Config::update(|config| {
        ensure!(
            !config.machines.contains_key(record.target.as_str())
                && !config.targets.contains_key(&record.target),
            "machine or target {:?} was added concurrently; the VM is retained",
            record.target
        );
        config
            .machines
            .insert(MachineId::new(record.target.clone())?, machine.clone());
        let container = ContainerTemplate {
            gpus: None,
            shm_size: None,
            memory_hard_limit: None,
            image: image.into(),
            pull_policy: Default::default(),
            platform: Some(platform.into()),
            cpus: Some(args.cpus.to_string()),
            memory: Some(format!("{}g", args.memory_gib)),
            environment: Default::default(),
            workspace_storage: Default::default(),
            build_cache: None,
        };
        let ssh = ssh.clone();
        config.targets.insert(
            record.target.clone(),
            match args.runtime {
                Ec2Runtime::Podman => TargetTemplate::SshPodman { ssh, container },
                Ec2Runtime::Nitro => TargetTemplate::SshNitro { ssh, container },
            },
        );
        // A configured disabled kind suppresses runtime discovery, so a
        // Podman or Nitro host never acquires a second, usable bare target.
        let raw = mj_core::config::unique_config_id(
            &config.targets,
            &format!("{}-raw", record.target.chars().take(60).collect::<String>()),
        );
        let Machine::Ssh {
            ssh,
            workspace_prefix,
            ..
        } = &machine
        else {
            unreachable!("new EC2 hosts are SSH machines")
        };
        config.targets.insert(
            raw.clone(),
            TargetTemplate::SshBare {
                ssh: ssh.clone(),
                workspace_prefix: workspace_prefix.clone(),
                permissions: mj_core::config::PermissionMode::Guardian,
            },
        );
        config.disabled_targets.insert(raw);
        Ok(())
    })?;
    // Provisioning is complete. Image warming owns only its image gate,
    // so destroying the registered host never waits for this download.
    record.attempts.last_mut().expect("current attempt").outcome = "created".into();
    record.save(root)?;
    drop(lock.take());
    eprintln!(
        "Registered {} target {}.",
        args.runtime.label(),
        record.target
    );
    match Config::load() {
        Ok(config) => {
            let ssh_target = (&ssh).into();
            let engine_ready = if args.runtime == Ec2Runtime::Nitro {
                match mj_controller::controller::ensure_microvm_engine(
                    &ssh_target,
                    &ProcessExecutor,
                ) {
                    Ok(()) => true,
                    Err(error) => {
                        eprintln!(
                            "Warning: Nitro engine preparation failed: {error:#}. The host is registered."
                        );
                        false
                    }
                }
            } else {
                true
            };
            std::thread::scope(|scope| {
                if args.runtime == Ec2Runtime::Podman {
                    let ssh_target = &ssh_target;
                    scope.spawn(move || {
                        let platform = mj_controller::targets::TargetPlatform {
                            os: mj_controller::targets::TargetOs::Linux,
                            architecture: if platform == "linux/amd64" { "x86_64" } else { "aarch64" },
                        };
                        if let Err(error) = mj_controller::controller::prestage_host_container_worker(&ProcessExecutor, ssh_target, platform) {
                            eprintln!("Warning: worker pre-stage failed: {error:#}. The host is registered.");
                        }
                    });
                }
                if engine_ready {
                    for refresh in mj_controller::targets::image_refresh_plan(
                        &config,
                        [record.target.as_str()],
                        None,
                    )
                    .pulls
                    {
                        eprintln!("Preloading {} on {}.", refresh.image, record.target);
                        scope.spawn(move || {
                            if let Err(error) = mj_daemon::pollers::refresh_prepared_host_image(&refresh, &ProcessExecutor, &|_| {}) {
                                eprintln!("Warning: dev image predownload failed for {}: {error:#}. The host is registered; the background image refresher can retry.", refresh.image);
                            }
                        });
                    }
                }
            });
        }
        Err(error) => eprintln!(
            "Warning: could not plan EC2 image warming: {error:#}\nThe host is registered; the background image refresher can retry."
        ),
    }
    Ok(
        json!({"instance_id":id,"target":record.target,"region":record.region,"zone":placement.zone,"instance_type":placement.instance_type,"public_ip":host,"zfs_cache":local_nvme,"operation":record.operation}),
    )
}

fn cleanup_command(record: &Record) -> String {
    let mut command = crate::mj_command(&format!(
        "ec2 destroy {} --region {}",
        record.operation, record.region
    ));
    if let Some(profile) = &record.aws_profile {
        command.push_str(&format!(
            " --aws-profile {}",
            mj_core::targets::posix_quote(profile)
        ));
    }
    command
}

fn lock_target(root: &Path, target: &str) -> Result<mj_core::file_lock::FileLock> {
    validate_id("EC2 target", target)?;
    let locks = root.join("locks");
    fs::create_dir_all(&locks)?;
    let file = fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .read(true)
        .write(true)
        .open(locks.join(format!("{target}.lock")))?;
    file.lock()?;
    Ok(mj_core::file_lock::FileLock::new(file))
}

fn connection(record: &Record, root: &Path, host: &str) -> Result<SshConnection> {
    connection_for_user(record, root, host, "ubuntu")
}

fn connection_for_user(
    record: &Record,
    root: &Path,
    host: &str,
    user: &str,
) -> Result<SshConnection> {
    let directory = record.directory(root)?;
    Ok(SshConnection {
        host: host.into(),
        user: Some(user.into()),
        identity_file: Some(directory.join("id_ed25519")),
        extra_args: vec![
            "-o".into(),
            "IdentitiesOnly=yes".into(),
            "-o".into(),
            "StrictHostKeyChecking=accept-new".into(),
            "-o".into(),
            format!(
                "UserKnownHostsFile={}",
                directory.join("known_hosts").display()
            ),
        ],
        os: Default::default(),
    })
}

fn execute_ssh(
    ssh: &SshConnection,
    script: &str,
    input: &[u8],
) -> Result<mj_core::targets::CommandOutput> {
    let command = mj_core::targets::ssh_command_owned(
        SshTrafficClass::Control,
        &ssh.into(),
        vec!["sh".into(), "-c".into(), script.to_owned()],
    )
    .purpose("run EC2 host bootstrap command");
    let output = if input.is_empty() {
        ProcessExecutor.execute(&command)?
    } else {
        ProcessExecutor.execute_with_stdin(&command, &mut &input[..])?
    };
    mj_core::targets::checked_command_output(&command, output)
}

fn inventory(args: &ListArgs, root: &Path) -> Result<(Vec<Value>, bool)> {
    let saved = records(root)?;
    let mut regions = std::collections::BTreeSet::new();
    if let Some(region) = &args.aws.region {
        regions.insert(Some(region.clone()));
    } else {
        for record in &saved {
            if record.aws_profile == args.aws.aws_profile {
                regions.insert(Some(record.region.clone()));
                regions.extend(
                    record
                        .attempts
                        .iter()
                        .map(|attempt| Some(attempt.region.clone())),
                );
            }
        }
        if regions.is_empty() {
            regions.insert(None);
        }
    }
    let mut rows = Vec::new();
    let mut complete = true;
    for region in regions {
        let cloud = Cloud::new(AwsArgs {
            region: region.clone(),
            ..args.aws.clone()
        });
        match cloud.instances() {
            Ok(instances) => {
                for instance in instances {
                    rows.push(json!({"instance_id":instance["InstanceId"],"target":tag(&instance,"mj:target"),"operation":tag(&instance,"mj:operation"),"state":instance["State"]["Name"],"instance_type":instance["InstanceType"],"zone":instance["Placement"]["AvailabilityZone"],"public_ip":instance["PublicIpAddress"],"region":region,"market":if instance["InstanceLifecycle"] == "spot" { "spot" } else { "on-demand" }}));
                }
            }
            Err(error) => {
                // A region not opted in must not hide hosts in other regions.
                // Other inventory errors remain visible and fail the command.
                if refusal(&error, false) != Some(Refusal::Region) {
                    complete = false;
                }
                rows.push(json!({"region":region,"state":"inventory unavailable","error":format!("{error:#}")}));
            }
        }
    }
    for record in saved {
        if args
            .aws
            .region
            .as_deref()
            .is_some_and(|region| region != record.region)
            || args.aws.aws_profile != record.aws_profile
        {
            continue;
        }
        let existing = rows
            .iter()
            .position(|row| row["operation"] == record.operation);
        let in_inventory = existing.is_some();
        let index = if let Some(index) = existing {
            index
        } else {
            rows.push(json!({"instance_id":record.instance_id,"target":record.target,"operation":record.operation,"state": if record.state == RecordState::CleanedUp { "attempts cleaned up" } else { "incomplete or no longer in AWS inventory" },"region":record.region}));
            rows.len() - 1
        };
        rows[index]["market"] = json!(if record.spot { "spot" } else { "on-demand" });
        if record.launch_uncertain {
            rows[index]["state"] = json!("uncertain launch");
            rows[index]["client_token"] = json!(record.operation);
            rows[index]["discovery"] = json!(if record.spot {
                "list searched instance operation tags; destroy searches instance client-token and operation tags, and spot request operation tags"
            } else {
                "list searched instance operation tags; destroy searches instance client-token and operation tags"
            });
        } else if record.instance_missing && !in_inventory {
            rows[index]["state"] = json!("instance not visible; retry destroy");
        }
        rows[index]["attempts"] = serde_json::to_value(&record.attempts)?;
    }
    Ok((rows, complete))
}

fn list(args: ListArgs, root: &Path) -> Result<()> {
    let (rows, complete) = inventory(&args, root)?;
    if args.json {
        println!("{}", serde_json::to_string_pretty(&rows)?);
    } else {
        println!("TARGET\tINSTANCE\tTYPE\tZONE\tREGION\tMARKET\tSTATE\tPUBLIC IP\tOPERATION");
        for row in &rows {
            println!(
                "{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}\t{}",
                text_field(row, "target"),
                text_field(row, "instance_id"),
                text_field(row, "instance_type"),
                text_field(row, "zone"),
                text_field(row, "region"),
                text_field(row, "market"),
                text_field(row, "state"),
                text_field(row, "public_ip"),
                text_field(row, "operation")
            );
            if let Some(token) = row["client_token"].as_str() {
                println!(
                    "  Client token: {token}; discovery: {}",
                    text_field(row, "discovery")
                );
            }
            if let Some(error) = row["error"].as_str() {
                println!("  {error}");
            }
            if let Some(attempts) = row["attempts"].as_array() {
                for attempt in attempts {
                    println!("  {}", attempt_text(&Attempt::deserialize(attempt)?));
                }
            }
        }
    }
    ensure!(
        complete,
        "some regions could not be inventoried; see inventory errors above"
    );
    Ok(())
}

fn text_field<'a>(value: &'a Value, key: &str) -> &'a str {
    value[key].as_str().unwrap_or("-")
}

fn find_record(root: &Path, host: &str) -> Result<Option<Record>> {
    let mut matches = records(root)?
        .into_iter()
        .filter(|record| record.matches_selector(host));
    let record = matches.next();
    ensure!(
        matches.next().is_none(),
        "multiple provisioning records match {host}; use an operation ID"
    );
    Ok(record)
}

struct HostLocation {
    target: String,
    // Needed only for managed hosts without a local record. Local discovery
    // retains no record snapshot across the wait for the target lock.
    instance: Option<Value>,
}

fn locate_host(args: &DestroyArgs, root: &Path) -> Result<HostLocation> {
    let mut matches = records(root)?
        .into_iter()
        .filter(|record| record.matches_selector(&args.host));
    if let Some(record) = matches.next() {
        // Saving a replacement can briefly expose both history and its new
        // operation. Discovery needs only their common lock name.
        ensure!(
            matches.all(|other| other.target == record.target),
            "multiple targets match {}; use an operation ID",
            args.host
        );
        return Ok(HostLocation {
            target: record.target,
            instance: None,
        });
    }
    let cloud = Cloud::new(args.aws.clone());
    let instances = cloud.instances()?;
    let matches: Vec<_> = instances
        .iter()
        .filter(|instance| {
            instance["InstanceId"] == args.host
                || tag(instance, "mj:target").as_deref() == Some(&args.host)
                || tag(instance, "mj:operation").as_deref() == Some(&args.host)
        })
        .collect();
    let live: Vec<_> = matches
        .iter()
        .copied()
        .filter(|instance| instance["State"]["Name"] != "terminated")
        .collect();
    let matches = if live.is_empty() { matches } else { live };
    ensure!(
        matches.len() <= 1,
        "multiple VMs match {}; use an instance or operation ID",
        args.host
    );
    let instance = matches.first().context(format!(
        "no mj-managed host or local provisioning operation matches {:?}",
        args.host
    ))?;
    Ok(HostLocation {
        target: tag(instance, "mj:target").context("managed instance has no target tag")?,
        instance: Some((*instance).clone()),
    })
}

fn destroy(args: DestroyArgs, root: &Path) -> Result<()> {
    let location = locate_host(&args, root)?;
    destroy_located(args, root, location)
}

fn destroy_located(args: DestroyArgs, root: &Path, location: HostLocation) -> Result<()> {
    // Only the owner of this lock chooses which operation the selector means.
    // A capacity search can replace its record while destroy waits for it.
    let _lock = lock_target(root, &location.target)?;
    let saved = find_record(root, &args.host)?;
    ensure!(
        saved.is_some() || location.instance.is_some(),
        "provisioning operation {:?} no longer exists",
        args.host
    );
    if let Some(record) = &saved {
        ensure!(
            record.target == location.target,
            "EC2 selector changed targets while waiting for its lock"
        );
    }
    if args.forget_uncertain {
        let record = saved
            .as_ref()
            .context("--forget-uncertain requires a local record")?;
        ensure!(
            record.launch_uncertain || record.instance_missing,
            "--forget-uncertain applies only to an uncertain launch or an instance EC2 did not list"
        );
        if record.instance_missing && !record.launch_uncertain {
            ensure_instance_not_running(record, &args.aws)?;
            println!(
                "Forgot local operation {} and its keys; EC2 does not list instance {} as running, and AWS resources and configuration were not deleted.",
                record.operation,
                record.instance_id.as_deref().unwrap_or("-")
            );
        } else {
            println!(
                "Forgot local operation {} and its keys; AWS resources and configuration were not checked or deleted.",
                record.operation
            );
        }
        fs::remove_dir_all(record.directory(root)?)?;
        return Ok(());
    }
    if let Some(record) = &saved
        && record.state != RecordState::Active
    {
        fs::remove_dir_all(record.directory(root)?)?;
        println!("Destroyed {}.", record.target);
        return Ok(());
    }
    let mut cloud = Cloud::new(args.aws.clone());
    if let Some(record) = &saved {
        if cloud.options.region.is_none() {
            cloud.options.region = Some(record.region.clone());
        }
        if cloud.options.aws_profile.is_none() {
            cloud.options.aws_profile.clone_from(&record.aws_profile);
        }
        ensure!(
            cloud.options.region.as_deref() == Some(&record.region)
                && cloud.options.aws_profile == record.aws_profile,
            "AWS region/profile differs from the saved host; use the recorded region/profile"
        );
    }
    let identity = cloud.call("sts", &["get-caller-identity"], json!({}))?;
    let account = identity["Account"]
        .as_str()
        .context("AWS identity has no account ID")?;
    let record = if let Some(record) = saved {
        ensure!(
            record.account == account,
            "AWS account {account} differs from the host's account {}; select its original credentials",
            record.account
        );
        record
    } else {
        let instance = location
            .instance
            .context("managed host disappeared before teardown")?;
        Record {
            account: account.to_owned(),
            operation: tag(&instance, "mj:operation")
                .context("managed instance has no operation tag")?,
            target: location.target,
            region: cloud
                .options
                .region
                .clone()
                .context("pass --region when destroying a host with no local record")?,
            aws_profile: cloud.options.aws_profile.clone(),
            instance_id: instance["InstanceId"].as_str().map(str::to_owned),
            spot: instance["InstanceLifecycle"] == "spot",
            launch_uncertain: false,
            spot_request_resolved: false,
            spot_request_id: instance["SpotInstanceRequestId"]
                .as_str()
                .map(str::to_owned),
            instance_terminated: false,
            instance_missing: false,
            launch_acknowledged: false,
            state: RecordState::Active,
            attempts: Vec::new(),
        }
    };
    cleanup_record(&cloud, &record, root)?;
    println!("Destroyed {}.", record.target);
    Ok(())
}

// Refuse to forget an acknowledged instance EC2 still lists. Inventory can
// catch up between a failed destroy and an immediate --forget-uncertain, and
// forgetting would delete the only local record and key of a running VM.
fn ensure_instance_not_running(record: &Record, args: &AwsArgs) -> Result<()> {
    let Some(id) = record.instance_id.as_deref() else {
        return Ok(());
    };
    if let Some(region) = &args.region {
        ensure!(
            region == &record.region,
            "AWS region/profile differs from the saved host; use the recorded region/profile"
        );
    }
    if args.aws_profile.is_some() {
        ensure!(
            args.aws_profile == record.aws_profile,
            "AWS region/profile differs from the saved host; use the recorded region/profile"
        );
    }
    let cloud = Cloud::new(AwsArgs {
        region: Some(record.region.clone()),
        aws_profile: record.aws_profile.clone(),
    });
    let identity = cloud.call("sts", &["get-caller-identity"], json!({}))?;
    let account = identity["Account"]
        .as_str()
        .context("AWS identity has no account ID")?;
    ensure!(
        account == record.account,
        "AWS account {account} differs from the host's account {}; select its original credentials",
        record.account
    );
    let response = cloud.ec2(
        "describe-instances",
        json!({"Filters":[{"Name":"instance-id","Values":[id]}]}),
    )?;
    for reservation in response["Reservations"]
        .as_array()
        .context("AWS returned no Reservations")?
    {
        for instance in reservation["Instances"]
            .as_array()
            .context("AWS returned no Instances")?
        {
            ensure!(
                instance["State"]["Name"] == "terminated",
                "EC2 still lists instance {id}; run destroy without --forget-uncertain"
            );
        }
    }
    Ok(())
}

// Caller owns the target lock. Keys/config disappear only after cloud cleanup.
fn cleanup_record(cloud: &Cloud, record: &Record, root: &Path) -> Result<()> {
    let directory = record.directory(root)?;
    let mut spot_request_resolved = record.spot_request_resolved;
    if record.spot && record.spot_request_id.is_none() {
        let requests = cloud.ec2(
            "describe-spot-instance-requests",
            json!({"Filters":managed_filters(Some(&record.operation))}),
        )?;
        let requests = requests["SpotInstanceRequests"]
            .as_array()
            .context("AWS returned no SpotInstanceRequests")?;
        for request in requests {
            ensure!(
                matches!(
                    request["State"].as_str(),
                    Some("open" | "active" | "closed" | "cancelled" | "failed")
                ),
                "spot request has an unknown state; retain the operation for inspection"
            );
        }
        let ids: Vec<_> = requests
            .iter()
            .filter(|request| request["State"] == "open" || request["State"] == "active")
            .map(|request| {
                request["SpotInstanceRequestId"]
                    .as_str()
                    .context("spot request has no ID")
            })
            .collect::<Result<_>>()?;
        if !ids.is_empty() {
            cloud.ec2(
                "cancel-spot-instance-requests",
                json!({"SpotInstanceRequestIds":ids}),
            )?;
        }
        if record.launch_uncertain && !requests.is_empty() && !spot_request_resolved {
            let mut updated = record.clone();
            updated.spot_request_resolved = true;
            updated.save(root)?;
            spot_request_resolved = true;
        }
    }
    let mut instances = cloud.instances()?;
    if record.launch_uncertain {
        let response = cloud.ec2(
            "describe-instances",
            json!({"Filters":[{"Name":"client-token","Values":[record.operation]}]}),
        )?;
        for reservation in response["Reservations"]
            .as_array()
            .context("AWS returned no Reservations")?
        {
            for instance in reservation["Instances"]
                .as_array()
                .context("AWS returned no Instances")?
            {
                if !instances
                    .iter()
                    .any(|i| i["InstanceId"] == instance["InstanceId"])
                {
                    instances.push(instance.clone());
                }
            }
        }
    }
    let matches: Vec<_> = instances
        .iter()
        .filter(|instance| {
            tag(instance, "mj:operation").as_deref() == Some(&record.operation)
                || (record.launch_uncertain && instance["ClientToken"] == record.operation)
        })
        .collect();
    ensure!(
        matches.len() <= 1,
        "operation {} owns more than one VM; inspect its AWS tags before destroying it",
        record.operation
    );
    eprintln!(
        "Destroying {} and its sessions, disks, and owned cloud resources.",
        record.target
    );
    // A discovered spot instance names its own request, so cancelling that ID
    // resolves the request even when request tags are missing or not visible.
    let mut progress = record.clone();
    if record.launch_uncertain
        && record.spot
        && !spot_request_resolved
        && let Some(id) = matches
            .first()
            .and_then(|instance| instance["SpotInstanceRequestId"].as_str())
    {
        progress.spot_request_id = Some(id.to_owned());
        progress.spot_request_resolved = true;
        progress.save(root)?;
        spot_request_resolved = true;
    }
    if record.launch_uncertain && record.spot && !spot_request_resolved {
        bail!(
            "launch outcome is uncertain; no spot request was found by operation tags. Retry destroy later, or check AWS and use --forget-uncertain to delete only the local record and keys"
        );
    }
    if record.launch_uncertain && matches.is_empty() {
        bail!(
            "launch outcome is uncertain; instance client-token and operation tags{} found no instance. Retry destroy later, or check AWS and use --forget-uncertain to delete only the local record and keys",
            if record.spot {
                " and spot request operation tags"
            } else {
                ""
            }
        );
    }
    if let Some(instance) = matches.first() {
        ensure!(
            tag(instance, "mj:operation").as_deref() == Some(&record.operation)
                || (record.launch_uncertain && instance["ClientToken"] == record.operation),
            "instance ownership does not match provisioning record"
        );
        terminate_record(
            cloud,
            record,
            &mut progress,
            instance,
            spot_request_resolved,
            root,
        )?;
    } else if let Some(id) = &record.instance_id {
        // A saved ID disappearing from tagged inventory does not authorize
        // deleting its key or config while an untagged VM might still run.
        // A terminated VM cannot run, so it does not block cleanup.
        let response = cloud.ec2(
            "describe-instances",
            json!({"Filters":[{"Name":"instance-id","Values":[id]}]}),
        )?;
        let mut listed = Vec::new();
        for reservation in response["Reservations"]
            .as_array()
            .context("AWS returned no Reservations")?
        {
            listed.extend(
                reservation["Instances"]
                    .as_array()
                    .context("AWS returned no Instances")?
                    .iter(),
            );
        }
        if listed.is_empty() {
            // EC2's instance inventory is eventually consistent, so a launch
            // this build acknowledged can be absent for a short time. Older
            // records and discovered hosts never had that window: their launch
            // predates this check, so an empty result means EC2 has forgotten
            // a terminated VM and cleanup may finish.
            if (record.launch_acknowledged || record.instance_missing)
                && !record.instance_terminated
            {
                if !record.instance_missing {
                    progress.instance_missing = true;
                    progress.save(root)?;
                }
                bail!(
                    "saved instance {id} is not visible in EC2; a recent launch can be absent from inventory briefly. Retry destroy later, or check AWS and use --forget-uncertain to delete only the local record and keys"
                );
            }
        } else {
            // EC2 lists the instance, so it is no longer missing even if its
            // operation tags need attention before cleanup can proceed.
            if record.instance_missing {
                progress.instance_missing = false;
                progress.save(root)?;
            }
            ensure!(
                listed.len() == 1,
                "saved instance {id} matched more than one EC2 instance; inspect its AWS tags before destroying it"
            );
            let instance = listed[0];
            ensure!(
                tag(instance, "mj:operation").as_deref() == Some(&record.operation),
                "saved instance {id} exists without expected ownership tags; restore its tags before destroying it"
            );
            terminate_record(
                cloud,
                record,
                &mut progress,
                instance,
                spot_request_resolved,
                root,
            )?;
        }
    }
    if let Some(request_id) = &progress.spot_request_id
        && let Err(error) = cloud.ec2(
            "cancel-spot-instance-requests",
            json!({"SpotInstanceRequestIds":[request_id]}),
        )
        && !aws_error_code(&error, "InvalidSpotInstanceRequestID.NotFound")
        && !aws_error_code(&error, "IncorrectState")
    {
        return Err(error);
    }
    let addresses = cloud.ec2(
        "describe-addresses",
        json!({"Filters":managed_filters(Some(&record.operation))}),
    )?;
    for address in addresses["Addresses"]
        .as_array()
        .context("AWS returned no Addresses")?
    {
        if let Some(association) = address["AssociationId"].as_str() {
            cloud.ec2("disassociate-address", json!({"AssociationId":association}))?;
        }
        cloud.ec2(
            "release-address",
            json!({"AllocationId":address["AllocationId"]}),
        )?;
    }
    let filters = managed_filters(Some(&record.operation));
    let groups = cloud.ec2("describe-security-groups", json!({"Filters":filters}))?;
    for group in groups["SecurityGroups"]
        .as_array()
        .context("AWS returned no SecurityGroups")?
    {
        cloud.ec2("delete-security-group", json!({"GroupId":group["GroupId"]}))?;
    }
    let keys = cloud.ec2(
        "describe-key-pairs",
        json!({"Filters":managed_filters(Some(&record.operation))}),
    )?;
    for key in keys["KeyPairs"]
        .as_array()
        .context("AWS returned no KeyPairs")?
    {
        cloud.ec2("delete-key-pair", json!({"KeyPairId":key["KeyPairId"]}))?;
    }
    retire_host_snapshot_cache(&directory.join("id_ed25519"));
    remove_configuration(record, root, &config_path())?;
    if directory.exists() {
        fs::remove_dir_all(&directory)
            .with_context(|| format!("remove local EC2 keys {}", directory.display()))?;
    }
    Ok(())
}

// Terminates an instance the record owns. The confirmed termination is saved
// so a retry never depends on EC2 still listing a terminated VM, and a stale
// missing-inventory observation cannot authorize --forget-uncertain.
fn terminate_record(
    cloud: &Cloud,
    record: &Record,
    progress: &mut Record,
    instance: &Value,
    spot_request_resolved: bool,
    root: &Path,
) -> Result<()> {
    if instance["State"]["Name"] != "terminated" {
        cloud.ec2(
            "terminate-instances",
            json!({"InstanceIds":[instance["InstanceId"]]}),
        )?;
        cloud.call(
            "ec2",
            &["wait", "instance-terminated"],
            json!({"InstanceIds":[instance["InstanceId"]]}),
        )?;
    }
    if record.launch_uncertain || !record.instance_terminated || record.instance_missing {
        progress.launch_uncertain = false;
        progress.spot_request_resolved = spot_request_resolved;
        progress.instance_id = instance["InstanceId"].as_str().map(str::to_owned);
        progress.instance_terminated = true;
        progress.instance_missing = false;
        progress.save(root)?;
    }
    Ok(())
}

/// The destroyed VM took its snapshot cache copies with it, so forget the rows
/// that would otherwise retry its address until they expire. Never fails the
/// destroy: the rows stay for the expiry sweep, which backs off the dead host.
fn retire_host_snapshot_cache(key: &Path) {
    let data_dir = mj_core::config::DataLayout::current().root().to_path_buf();
    if mj_core::config::ensure_may_control_store(&data_dir, "retire host snapshot cache").is_err() {
        return;
    }
    match mj_controller::controller::retire_host_snapshot_cache_for_ssh_identity(key) {
        Ok(0) => {}
        Ok(retired) => eprintln!("Forgot {retired} snapshot cache copies on the destroyed host."),
        Err(error) => eprintln!(
            "Warning: could not forget the destroyed host's snapshot cache copies: {error:#}"
        ),
    }
}

fn remove_configuration(record: &Record, root: &Path, path: &Path) -> Result<()> {
    let key = record.directory(root)?.join("id_ed25519");
    let machine_id = MachineId::new(record.target.clone())?;
    Config::update_to(path, |config| {
        let ours = matches!(config.machines.get(&machine_id),Some(Machine::Ssh { ssh,.. }) if ssh.identity_file.as_ref() == Some(&key));
        if ours {
            let targets: Vec<_> = config
                .machine_runtimes(&machine_id)
                .map(|(id, _)| id.to_owned())
                .collect();
            for target in targets {
                config.targets.remove(&target);
                config.disabled_targets.remove(&target);
            }
            config.machines.remove(&machine_id);
        }
        Ok(())
    })?;
    Ok(())
}

/// Re-apply the tuning `bootstrap` installs to a host that already exists:
/// the kernel limits land from the same script, over SSH, with sudo.
fn tune(args: TuneArgs) -> Result<()> {
    let config = Config::load()?;
    let Some(Machine::Ssh { ssh, .. }) = config.machines.get(args.host.as_str()) else {
        bail!(
            "no ssh machine named {:?}; check the name with `mj ec2 list`",
            args.host
        );
    };
    eprintln!(
        "Applying mj's kernel limits to {} ({}).",
        args.host, ssh.host
    );
    execute_ssh(
        ssh,
        "sudo bash -s",
        include_str!("ec2_sysctl.sh").as_bytes(),
    )?;
    let readback = execute_ssh(
        ssh,
        "printf 'fs.inotify.max_user_instances='; cat /proc/sys/fs/inotify/max_user_instances;\
             printf 'kernel.keys.maxkeys='; cat /proc/sys/kernel/keys/maxkeys",
        &[],
    )?;
    let stdout = String::from_utf8_lossy(&readback.stdout);
    let value = |key: &str| stdout.lines().find_map(|line| line.strip_prefix(key));
    eprintln!(
        "{} now allows {} inotify instances and {} kernel keys per user.",
        args.host,
        value("fs.inotify.max_user_instances=").unwrap_or("?"),
        value("kernel.keys.maxkeys=").unwrap_or("?"),
    );
    Ok(())
}

fn bootstrap(zfs_cache: bool) -> String {
    let storage_setup = if zfs_cache {
        include_str!("ec2_zfs.sh")
    } else {
        include_str!("ec2_ebs_podman.sh")
    };
    format!(
        r#"#!/bin/bash
set -euxo pipefail
{ssh_setup}
{sysctl_setup}
export DEBIAN_FRONTEND=noninteractive
apt-get update
# Match /mnt/optane so mbx can clone files immediately after writing.
printf 'options zfs zfs_bclone_enabled=1 zfs_bclone_wait_dirty=1\n' > /etc/modprobe.d/mj-zfs.conf
apt-get install -y podman uidmap slirp4netns fuse-overlayfs dbus-user-session git curl ca-certificates zfsutils-linux
modprobe zfs
{pool_setup}
{ebs_setup}
{storage_setup}
loginctl enable-linger ubuntu
systemctl start user@1000.service
sudo -u ubuntu XDG_RUNTIME_DIR=/run/user/1000 podman info --format '{{{{.Host.Security.Rootless}}}}:{{{{.Store.GraphDriverName}}}}'
"#,
        ssh_setup = include_str!("ec2_sshd.sh"),
        sysctl_setup = include_str!("ec2_sysctl.sh"),
        pool_setup = include_str!("ec2_zpool.sh"),
        ebs_setup = include_str!("ec2_ebs.sh"),
    )
}

fn nitro_bootstrap(architecture: &str) -> String {
    let release_arch = if architecture == "arm64" {
        "aarch64"
    } else {
        "x86_64"
    };
    // Crane hashes are from the checksums.txt release asset for google/go-containerregistry v0.22.1.
    // Firecracker hashes are from the matching firecracker-v1.18.0-<arch>.tgz.sha256.txt assets.
    let (crane_hash, firecracker_hash) = if architecture == "arm64" {
        (
            "898c0cff975f898a33e8c4580bdafb0e7c02c7faa33374e946762f97c4ab7110",
            "2a6130ff0338901ff9d7fbd73ce046c6b1c6123889dc84a34d678aa53bd0c0c2",
        )
    } else {
        (
            "0ab7a1d6932a213aed964ce97666c3077fe691c8606413674a8b3e0b9ec4cda0",
            "1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd",
        )
    };
    let ssh_setup = include_str!("ec2_sshd.sh");
    format!(
        r#"#!/bin/bash
set -euxo pipefail
{ssh_setup}
# AL2023 ships curl-minimal, which provides curl and conflicts with the curl package.
dnf install -y nftables e2fsprogs dracut git tar
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fL --retry 3 -o "$tmp/firecracker.tgz" https://github.com/firecracker-microvm/firecracker/releases/download/v1.18.0/firecracker-v1.18.0-{release_arch}.tgz
echo '{firecracker_hash}  '"$tmp/firecracker.tgz" | sha256sum -c -
tar -xzf "$tmp/firecracker.tgz" -C "$tmp"
install -m 0755 "$tmp/release-v1.18.0-{release_arch}/firecracker-v1.18.0-{release_arch}" /usr/local/bin/firecracker
install -m 0755 "$tmp/release-v1.18.0-{release_arch}/jailer-v1.18.0-{release_arch}" /usr/local/bin/jailer
curl -fL --retry 3 -o "$tmp/crane.tgz" https://github.com/google/go-containerregistry/releases/download/v0.22.1/go-containerregistry_Linux_{crane_arch}.tar.gz
echo '{crane_hash}  '"$tmp/crane.tgz" | sha256sum -c -
tar -xzf "$tmp/crane.tgz" -C "$tmp" crane
install -m 0755 "$tmp/crane" /usr/local/bin/crane
# Takes effect at the next boot; `mj ec2 create` reboots once cloud-init finishes.
grubby --update-kernel=ALL --args="nitro_enclaves.mempool=95%-1G"
"#,
        crane_arch = if architecture == "arm64" {
            "arm64"
        } else {
            "x86_64"
        },
    )
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use clap::Parser;

    // A subprocess fixture checks the AWS CLI's actual argv/JSON boundary and
    // failure ordering. It never reads real credentials or contacts AWS.
    const AWS_FIXTURE: &str = r#"#!/usr/bin/python3
import json, pathlib, sys
root = pathlib.Path(__file__).parent
args = sys.argv[1:]
service = next(a for a in args if a in ('ec2', 'ssm', 'sts', 'iam'))
pos = args.index(service)
op = args[pos+1]
if op == 'wait': op += ' ' + args[pos+2]
request = json.loads(args[args.index('--cli-input-json')+1])
with (root/'calls').open('a') as out: out.write(json.dumps({'operation':op,'request':request,'args':args})+'\n')
region = args[args.index('--region')+1]
resources = root/region if (root/'multi-region').exists() else root
resources.mkdir(exist_ok=True)
if not (root/'multi-region').exists(): assert region == 'us-east-1'
if (root/'errors.json').exists():
    for error in json.loads((root/'errors.json').read_text()):
        if error['operation'] != op: continue
        if error.get('region', region) != region: continue
        if error.get('instance_type', request.get('InstanceType')) != request.get('InstanceType'): continue
        if error.get('zone', request.get('Placement',{}).get('AvailabilityZone')) != request.get('Placement',{}).get('AvailabilityZone'): continue
        sys.exit('An error occurred ('+error['code']+') when calling the '+op+' operation: '+error['message'])
assert args[args.index('--cli-binary-format')+1] == 'base64'
response = {}
state = resources/'instance.json'
if op == 'get-caller-identity':
    account = (root/'account').read_text() if (root/'account').exists() else '123456789012'
    response = {'Account':account, 'Arn':f'arn:aws:iam::{account}:user/fixture'}
elif service == 'iam':
    role, profile = root/'iam-role.json', root/'iam-profile.json'
    if op in ('get-role', 'get-instance-profile'):
        path, kind = (role, 'Role') if op == 'get-role' else (profile, 'InstanceProfile')
        if not path.exists():
            sys.exit('An error occurred (NoSuchEntity) when calling the '+op+' operation: missing IAM resource')
        response = {kind:json.loads(path.read_text())}
    elif op == 'create-role':
        trust = json.loads(request['AssumeRolePolicyDocument'])
        assert trust['Statement'] == [{'Effect':'Allow', 'Principal':{'Service':'ec2.amazonaws.com'}, 'Action':'sts:AssumeRole'}]
        assert not role.exists()
        role.write_text(json.dumps({'RoleName':request['RoleName'], 'Description':request['Description']}))
        # Like AWS, CreateRole does not echo the description.
        response = {'Role':{'RoleName':request['RoleName']}}
    elif op == 'put-role-policy':
        assert request['RoleName'] == json.loads(role.read_text())['RoleName']
    elif op == 'create-instance-profile':
        assert not profile.exists()
        profile.write_text(json.dumps({'InstanceProfileName':request['InstanceProfileName'], 'Roles':[]}))
        response = {'InstanceProfile':json.loads(profile.read_text())}
    elif op == 'add-role-to-instance-profile':
        document = json.loads(profile.read_text())
        assert request['InstanceProfileName'] == document['InstanceProfileName']
        assert document['Roles'] == []
        document['Roles'].append(json.loads(role.read_text()))
        profile.write_text(json.dumps(document))
    else:
        sys.exit('unexpected IAM operation: '+op)
elif op == 'describe-instances':
    instance = json.loads(state.read_text()) if state.exists() else None
    by_id = any(f['Name']=='instance-id' for f in request.get('Filters', []))
    by_token = any(f['Name']=='client-token' for f in request.get('Filters', []))
    instances = [instance] if instance and not (root/'hide-instances').exists() and (by_token or by_id or not (root/'hide-tagged').exists()) else []
    if instances and ((by_token and (root/'hide-tagged').exists()) or (root/'untag-instance').exists()):
        import copy
        instances = [copy.deepcopy(instance)]; instances[0]['Tags'] = []
    if (root/'historical').exists() and instance:
        import copy
        old=copy.deepcopy(instance);old['InstanceId']='i-old';old['State']['Name']='terminated'
        next(t for t in old['Tags'] if t['Key']=='mj:operation')['Value']='f'*32
        instances.append(old)
    response = {'Reservations':[{'Instances':instances}] if instances else [], 'Padding':'x'*70000}
elif op == 'describe-availability-zones':
    response = {'AvailabilityZones':[{'ZoneName':region+'b'}, {'ZoneName':region+'a'}]}
elif op == 'describe-instance-type-offerings':
    filters = {f['Name']:f['Values'][0] for f in request['Filters']}
    absent = json.loads((root/'unoffered.json').read_text()) if (root/'unoffered.json').exists() else []
    response = {'InstanceTypeOfferings':[] if [region, filters['instance-type'], filters['location']] in absent else [{'InstanceType':filters['instance-type'], 'Location':filters['location']}]}
elif op == 'describe-instance-types':
    kind = {'ProcessorInfo':{'SupportedArchitectures':['x86_64']}}
    if (root/'nitro').exists(): kind['NitroEnclavesSupport'] = 'supported'
    if (root/'nvme').exists(): kind['InstanceStorageInfo'] = {'TotalSizeInGB':3800,'NvmeSupport':'required'}
    response = {'InstanceTypes':[kind]}
elif op == 'describe-subnets':
    zone = next((f['Values'][0] for f in request.get('Filters',[]) if f['Name']=='availability-zone'), region+'a')
    missing = json.loads((root/'missing-subnets.json').read_text()) if (root/'missing-subnets.json').exists() else []
    response = {'Subnets':[] if zone in missing else [{'SubnetId':'subnet-test','VpcId':'vpc-test','AvailabilityZone':zone}]}
elif op == 'get-parameter':
    if (root/'nitro').exists(): assert request['Name'] == '/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-6.18-x86_64'
    else: assert request['Name'] == '/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id'
    response = {'Parameter':{'Value':'ami-test'}}
elif op == 'describe-images':
    assert request['Owners'] == ['099720109477']
    response = {'Images':[{'RootDeviceName':'/dev/sda1'}]}
elif op == 'import-key-pair':
    import base64
    assert not (resources/'key.json').exists() and not (resources/'group.json').exists(), 'previous attempt was not cleaned before retry'
    assert base64.b64decode(request['PublicKeyMaterial']).startswith(b'ssh-ed25519 ')
    (resources/'key.json').write_text(json.dumps({'KeyPairId':'key-test','Tags':request['TagSpecifications'][0]['Tags']}))
elif op == 'create-security-group':
    (resources/'group.json').write_text(json.dumps({'GroupId':'sg-test','Tags':request['TagSpecifications'][0]['Tags']}))
    response = {'GroupId':'sg-test'}
elif op == 'run-instances':
    if 'IamInstanceProfile' in request:
        profile = json.loads((root/'iam-profile.json').read_text())
        assert request['IamInstanceProfile'] == {'Name':profile['InstanceProfileName']}
        assert profile['Roles'][0]['RoleName'] == profile['InstanceProfileName']
        propagated = root/'iam-profile-propagated'
        if not propagated.exists():
            propagated.touch()
            sys.exit('An error occurred (InvalidParameterValue) when calling the RunInstances operation: Invalid IAM Instance Profile name')
    assert request['MinCount'] == request['MaxCount'] == 1
    assert request['MetadataOptions']['HttpTokens'] == 'required'
    mappings = request['BlockDeviceMappings']
    if (root/'nitro').exists():
        assert len(mappings) == 1
        assert mappings[0]['DeviceName'] == '/dev/xvda'
        ebs = mappings[0]['Ebs']
    else:
        assert len(mappings) == 2
        assert mappings[0] == {
            'DeviceName': '/dev/sda1',
            'Ebs': {'VolumeSize': 16, 'VolumeType': 'gp3', 'Encrypted': True, 'DeleteOnTermination': True},
        }
        assert mappings[1]['DeviceName'] == '/dev/sdf'
        ebs = mappings[1]['Ebs']
    assert ebs['DeleteOnTermination'] is True
    assert ebs['Encrypted'] is True
    if (root/'ebs-settings').exists():
        expected = json.loads((root/'ebs-settings').read_text())
        assert {key:ebs[key] for key in expected} == expected
    else:
        assert ebs['VolumeSize'] == 200
        assert 'Throughput' not in ebs and 'Iops' not in ebs
    import base64
    bootstrap = base64.b64decode(request['UserData']).decode()
    assert '/etc/ssh/sshd_config.d/60-mj-mux.conf' in bootstrap
    assert 'MaxSessions 200\nMaxStartups 100:30:300' in bootstrap
    assert 'sshd -t\nsystemctl reload "$ssh_unit"' in bootstrap
    assert bootstrap.index('systemctl start "$ssh_unit"') < bootstrap.index('cat > /etc/ssh/sshd_config.d/60-mj-mux.conf')
    assert 'Include /etc/ssh/sshd_config.d/*.conf' in bootstrap
    if (root/'nitro').exists():
        assert request['EnclaveOptions'] == {'Enabled':True}
        assert 'dnf install -y nftables e2fsprogs dracut git tar\n' in bootstrap
        assert '\nreboot' not in bootstrap
        assert 'nitro_enclaves.mempool=95%-1G' in bootstrap
        assert 'firecracker-v1.18.0-x86_64.tgz' in bootstrap
        assert 'release-v1.18.0-x86_64/firecracker-v1.18.0-x86_64' in bootstrap
        assert '1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd' in bootstrap
        assert 'go-containerregistry_Linux_x86_64.tar.gz' in bootstrap
        assert '0ab7a1d6932a213aed964ce97666c3077fe691c8606413674a8b3e0b9ec4cda0' in bootstrap
        assert 'podman' not in bootstrap.lower() and 'zfs' not in bootstrap.lower()
        assert '/mnt/ebs' not in bootstrap
    elif (root/'nvme').exists():
        assert 'cache_dir = "/mnt/nvme/mbx"' in bootstrap
        assert 'graphroot = "/mnt/nvme/podman"' in bootstrap
        assert 'mount_program = "/usr/bin/fuse-overlayfs"' in bootstrap
        assert 'Requires=mj-ec2-cache.service' in bootstrap
        assert 'ln -sfn /mnt/nvme/podman /home/ubuntu/.local/share/containers' in bootstrap
    else:
        assert 'cache_dir = "/mnt/ebs/mbx"' in bootstrap
        assert 'graphroot = "/home/ubuntu/.local/share/containers/storage"' in bootstrap
        assert 'mount_program = "/usr/bin/fuse-overlayfs"' in bootstrap
        assert '/mnt/nvme/podman' not in bootstrap
    if not (root/'nitro').exists():
        assert ' zfsutils-linux\n' in bootstrap
        assert 'compression=lz4' in bootstrap
        assert 'mj-ec2-create-pool -m legacy mjebs "$ebs_disk"' in bootstrap
        assert 'mjebs /mnt/ebs zfs defaults,x-systemd.requires=zfs-import.target 0 0' in bootstrap
        assert 'options zfs zfs_bclone_enabled=1 zfs_bclone_wait_dirty=1' in bootstrap
        assert '/mnt/ebs/tmp /tmp none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0' in bootstrap
        assert '/mnt/ebs/ubuntu /home/ubuntu none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0' in bootstrap
        assert 'RequiresMountsFor=/mnt/ebs /home/ubuntu /tmp' in bootstrap
        assert bootstrap.index('mountpoint -q /home/ubuntu || mount /home/ubuntu') < bootstrap.index('/home/ubuntu/.config/mbx/config.toml')
        assert bootstrap.index('/home/ubuntu/.config/containers/storage.conf') < bootstrap.index('systemctl start user@1000.service')
        assert '/etc/sysctl.d/90-mj-limits.conf' in bootstrap
        for sysctl in ['fs.inotify.max_user_instances = 8192','fs.inotify.max_user_watches = 1048576','user.max_inotify_instances = 8192','kernel.keys.maxkeys = 4096','kernel.keys.maxbytes = 409600']:
            assert sysctl in bootstrap, sysctl
        assert bootstrap.index('cat > /etc/sysctl.d/90-mj-limits.conf') < bootstrap.index('sysctl --system')
    if (root/'fail-launch').exists(): sys.exit('An error occurred (InsufficientInstanceCapacity) when calling the RunInstances operation: capacity unavailable')
    tags = next(t['Tags'] for t in request['TagSpecifications'] if t['ResourceType']=='instance')
    assert next(t['Value'] for t in tags if t['Key']=='mj:operation') == request['ClientToken']
    instance = {'InstanceId':'i-test','State':{'Name':'running'},'Placement':request['Placement'],'InstanceType':request['InstanceType'],'ClientToken':request['ClientToken'],'PublicIpAddress':'192.0.2.1','Tags':tags}
    if 'InstanceMarketOptions' in request:
        instance['InstanceLifecycle'] = 'spot'
        instance['SpotInstanceRequestId'] = 'sir-test'
        (resources/'spot.json').write_text(json.dumps({'SpotInstanceRequestId':'sir-test','State':'active'}))
    state.write_text(json.dumps(instance))
    if (root/'lost-launch-response').exists(): sys.exit('connection lost after launch; InsufficientInstanceCapacity in unrelated diagnostic')
    response = {'Instances':[instance]}
elif op == 'allocate-address':
    response = {'AllocationId':'eipalloc-test','PublicIp':'192.0.2.7','Tags':request['TagSpecifications'][0]['Tags']}
    (resources/'address.json').write_text(json.dumps(response))
elif op == 'associate-address':
    address=json.loads((resources/'address.json').read_text());address['AssociationId']='eipassoc-test';(resources/'address.json').write_text(json.dumps(address))
elif op == 'describe-spot-instance-requests':
    response = {'SpotInstanceRequests':[json.loads((resources/'spot.json').read_text())] if (resources/'spot.json').exists() and not (root/'hide-spot').exists() else []}
elif op == 'cancel-spot-instance-requests':
    assert request['SpotInstanceRequestIds'] == ['sir-test']
    (resources/'spot.json').unlink(missing_ok=True)
elif op == 'describe-addresses':
    response={'Addresses':[json.loads((resources/'address.json').read_text())] if (resources/'address.json').exists() else []}
elif op == 'disassociate-address':
    address=json.loads((resources/'address.json').read_text());address.pop('AssociationId');(resources/'address.json').write_text(json.dumps(address))
elif op == 'release-address': (resources/'address.json').unlink()
elif op == 'terminate-instances':
    if (root/'fail-terminate').exists(): sys.exit('termination refused')
    assert request['InstanceIds'] == ['i-test']
    instance = json.loads(state.read_text()); instance['State']['Name']='terminated'; state.write_text(json.dumps(instance))
elif op == 'describe-security-groups':
    assert any(f['Name']=='tag:mj:operation' for f in request['Filters'])
    response = {'SecurityGroups':[json.loads((resources/'group.json').read_text())] if (resources/'group.json').exists() else []}
elif op == 'describe-key-pairs':
    assert any(f['Name']=='tag:mj:operation' for f in request['Filters'])
    response = {'KeyPairs':[json.loads((resources/'key.json').read_text())] if (resources/'key.json').exists() else []}
elif op == 'delete-security-group':
    if (root/'fail-group-delete').exists(): sys.exit('An error occurred (DependencyViolation) when calling the DeleteSecurityGroup operation: in use')
    (resources/'group.json').unlink()
elif op == 'delete-key-pair': (resources/'key.json').unlink()
elif op not in ('authorize-security-group-ingress','wait instance-running','wait instance-terminated'):
    sys.exit('unexpected AWS operation: '+op)
print(json.dumps(response))
"#;

    const PODMAN_FIXTURE: &str = r#"#!/usr/bin/python3
import fcntl, json, os, pathlib, sys
root = pathlib.Path(__file__).parent
args = sys.argv[1:]
if args == ['info', '--format', '{{.Host.Security.Rootless}}:{{.Store.GraphDriverName}}']:
    print('true:overlay')
elif args[:2] == ['image', 'inspect']:
    if not (root/'image-ready').exists(): sys.exit(125)
    print('sha256:downloaded-image')
elif args == ['image', 'prune', '-f']:
    pass
elif args and args[0] == 'pull':
    if (root.parent/'parallel-podman').exists():
        import time
        home = pathlib.Path(os.environ['HOME'])
        (home/'pull-started').touch()
        for attempt in range(500):
            if (home/'worker-started').exists(): break
            time.sleep(0.01)
        else: sys.exit('worker prestaging did not overlap the image pull')
    config = pathlib.Path(os.environ['MJ_CONFIG_DIR'])/'config.toml'
    assert config.exists() and 'builder' in config.read_text(), 'host must be registered before preloading'
    # Hard-won: c66e5f4: a slow preload held the operation lock and blocked destroy.
    with (config.parent/'ec2'/'locks'/'builder.lock').open('a') as operation:
        fcntl.flock(operation, fcntl.LOCK_EX | fcntl.LOCK_NB)
    locks = list((pathlib.Path(os.environ['MJ_DATA_DIR'])/'image-pulls').glob('*.lock'))
    assert len(locks) == 1, 'preload must use the shared mj image gate'
    with locks[0].open('a') as gate:
        try:
            fcntl.flock(gate, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            pass
        else:
            sys.exit('preload did not hold the cross-process image gate')
    (root/'image-pull-args').write_text(json.dumps(args))
    if (root/'fail-image-pull').exists():
        sys.stderr.write('download progress\n' * 5000 + 'registry refused the image download\n')
        sys.exit(1)
    (root/'image-ready').write_text('ready')
    print('sha256:downloaded-image')
else:
    sys.exit('unexpected Podman command: '+repr(args))
"#;

    fn fixture_child(name: &str, expected_warning: Option<&str>) -> bool {
        fixture_output(name, expected_warning).is_some()
    }

    fn fixture_output(name: &str, expected_warning: Option<&str>) -> Option<Output> {
        if std::env::var_os("MJ_EC2_FIXTURE_CHILD").is_some() {
            return None;
        }
        use std::os::unix::fs::PermissionsExt;
        let directory = tempfile::tempdir().unwrap();
        let bin = directory.path().join("bin");
        let remote_bin = directory.path().join("remote-bin");
        let remote_home = directory.path().join("remote-home");
        fs::create_dir(&bin).unwrap();
        fs::create_dir(&remote_bin).unwrap();
        fs::create_dir(&remote_home).unwrap();
        let uname = remote_bin.join("uname");
        fs::write(
            &uname,
            "#!/bin/sh\ncase \"$1\" in\n  -sm) printf 'Linux x86_64\\n' ;;\n  -s) printf 'Linux\\n' ;;\n  -m) printf 'x86_64\\n' ;;\n  -r) printf '6.18.56-126.188.amzn2023\\n' ;;\n  *) exec /usr/bin/uname \"$@\" ;;\nesac\n",
        )
        .unwrap();
        fs::set_permissions(&uname, fs::Permissions::from_mode(0o700)).unwrap();
        // The host's scripts lock with util-linux `flock`, which a Mac lacks.
        // This fake host has one installer at a time, so there it only has to exist.
        let flock = remote_bin.join("flock");
        fs::write(
            &flock,
            "#!/bin/sh\n[ ! -x /usr/bin/flock ] || exec /usr/bin/flock \"$@\"\n",
        )
        .unwrap();
        fs::set_permissions(&flock, fs::Permissions::from_mode(0o700)).unwrap();
        // Bootstrap failure diagnostics invoke `sudo -n tail ...`; never reach host sudo.
        let fake_sudo = remote_bin.join("sudo");
        fs::write(&fake_sudo, "#!/bin/sh\necho \"fake sudo: $*\" >&2\n").unwrap();
        fs::set_permissions(&fake_sudo, fs::Permissions::from_mode(0o700)).unwrap();
        let mbx_version = mj_controller::controller::MBX_VERSION;
        let cached_mbx = directory
            .path()
            .join("data")
            .join("mbx")
            .join(mbx_version)
            .join("x86_64")
            .join("mbx");
        fs::create_dir_all(cached_mbx.parent().unwrap()).unwrap();
        fs::write(
            &cached_mbx,
            format!(
                "#!/bin/sh\nif [ \"$1\" = --version ]; then printf 'mbx %s\\n' '{mbx_version}'; exit 0; fi\nif [ \"$1\" = setup ] && [ \"$2\" = --yes ]; then exit 0; fi\necho \"unexpected mbx invocation: $*\" >&2\nexit 1\n"
            ),
        )
        .unwrap();
        fs::set_permissions(&cached_mbx, fs::Permissions::from_mode(0o755)).unwrap();
        for (name, body) in [
            ("aws", AWS_FIXTURE),
            (
                "scp",
                concat!(
                    "#!/usr/bin/python3\nimport os, pathlib, shutil, sys\n",
                    "source = pathlib.Path(sys.argv[-2])\n",
                    "remote = sys.argv[-1].split(':', 1)[1]\n",
                    "dest = pathlib.Path(os.environ['MJ_EC2_FIXTURE_CHILD']) / 'remote-home' / remote\n",
                    "dest.parent.mkdir(parents=True, exist_ok=True)\n",
                    "shutil.copyfile(source, dest)\n",
                ),
            ),
            (
                "ssh",
                concat!(
                    "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$MJ_EC2_FIXTURE_CHILD/ssh-calls\"\n",
                    "case \" $* \" in *' -O check '*) exit 0 ;; *' ControlMaster=yes '*) exit 0 ;; esac\n",
                    "export HOME=\"$MJ_EC2_FIXTURE_CHILD/remote-home\" SHELL=/bin/bash\n",
                    "cd \"$HOME\" || exit 1\n",
                    "export PATH=\"$MJ_EC2_FIXTURE_CHILD/remote-bin:$PATH\"\n",
                    "unset XDG_CONFIG_HOME XDG_DATA_HOME\n",
                    "for remote_command do :; done\n",
                    // The host's boot ID lives in a fixture file that a reboot replaces.
                    "[ -e \"$MJ_EC2_FIXTURE_CHILD/boot_id\" ] || echo boot-1 > \"$MJ_EC2_FIXTURE_CHILD/boot_id\"\n",
                    "remote_command=$(printf '%s' \"$remote_command\" | sed \"s#/proc/sys/kernel/random/boot_id#$MJ_EC2_FIXTURE_CHILD/boot_id#g\")\n",
                    "case \"$remote_command\" in\n",
                    "*worker-binaries/.upload-*mkdir*|*mkdir*worker-binaries/.upload-*) if [ -e \"$MJ_EC2_FIXTURE_CHILD/parallel-podman\" ]; then touch \"$HOME/worker-started\"; tries=0; while [ ! -e \"$HOME/pull-started\" ]; do tries=$((tries+1)); [ \"$tries\" -lt 500 ] || exit 99; sleep 0.01; done; fi; exec sh -c \"$remote_command\" ;;\n",
                    "*hel-mbx-stage*) if [ -e \"$MJ_EC2_FIXTURE_CHILD/fail-mbx-upload\" ]; then sh -c \"$remote_command\"; exit 1; fi; exec sh -c \"$remote_command\" ;;\n",
                    "*'systemctl --no-block reboot'*) echo boot-2 > \"$MJ_EC2_FIXTURE_CHILD/boot_id\" ;;\n",
                    "*dmesg*) printf '6.18.56-126.188.amzn2023\\nnitro_enclaves: CMA pool: 49152 MiB reserved\\n' ;;\n",
                    // `tune` pipes the sysctl script to `sudo bash -s`; capture it
                    // instead of running it on the test host.
                    "*'sudo bash -s'*) printf 'MJOLNIR-SSH-SESSION-STARTED\\n'; cat > \"$MJ_EC2_FIXTURE_CHILD/tune-script\" ;;\n",
                    "*'cat /proc/sys/fs/inotify/max_user_instances'*) printf 'fs.inotify.max_user_instances=8192\nkernel.keys.maxkeys=4096\n' ;;\n",
                    "*microvm*\"'image' 'inspect'\"*) exit 125 ;;\n",
                    "*microvm*\"'pull'\"*) if [ -e \"$MJ_EC2_FIXTURE_CHILD/parallel-pulls\" ]; then marker=$(printf '%s' \"$remote_command\" | cksum | cut -d' ' -f1); mkdir -p \"$HOME/pull-barrier\"; touch \"$HOME/pull-barrier/$marker\"; tries=0; while [ \"$(ls \"$HOME/pull-barrier\" | wc -l)\" -lt 2 ]; do tries=$((tries+1)); [ \"$tries\" -lt 500 ] || exit 99; sleep 0.01; done; touch \"$HOME/pull-barrier/$marker.done\"; fi ;;\n",
                    "*) exec sh -c \"$remote_command\" ;;\nesac\n",
                ),
            ),
            ("podman", PODMAN_FIXTURE),
            ("cloud-init", "#!/bin/sh\nprintf 'status: done\\n'\n"),
        ] {
            let path = bin.join(name);
            fs::write(&path, body).unwrap();
            fs::set_permissions(&path, fs::Permissions::from_mode(0o700)).unwrap();
        }
        let mut paths = vec![bin];
        // The fake host must not find the developer's own mbx (for example
        // in ~/.cargo/bin), which mj refuses to manage; CI has none.
        paths.extend(
            std::env::split_paths(&std::env::var_os("PATH").unwrap())
                .filter(|directory| !directory.join("mbx").exists()),
        );
        let mut command = Command::new(std::env::current_exe().unwrap());
        command
            .args(["--exact", name, "--nocapture"])
            .env("MJ_EC2_FIXTURE_CHILD", directory.path())
            .env("MJ_CONFIG_DIR", directory.path().join("config"))
            .env("MJ_DATA_DIR", directory.path().join("data"))
            .env("MJ_INSTANCE", "ec2-fixture")
            .env(
                "MJ_WORKER_BINARY",
                mj_core::test_hooks::fake_worker_dispatcher(),
            )
            .env("MJ_SSH_CONTROL_MASTER", "0")
            .env("PATH", std::env::join_paths(paths).unwrap());
        let output = checked(&mut command, &[]).unwrap();
        if let Some(warning) = expected_warning {
            assert!(String::from_utf8_lossy(&output.stderr).contains(warning));
            assert!(
                String::from_utf8_lossy(&output.stderr)
                    .contains("registry refused the image download")
            );
        }
        Some(output)
    }

    fn create_args() -> CreateArgs {
        CreateArgs {
            instance_type: vec!["c8id.16xlarge".into()],
            types: Vec::new(),
            runtime: Ec2Runtime::Podman,
            cpus: 16,
            memory_gib: 32,
            mbx_remote: None,
            mbx_remote_region: None,
            zone: vec!["us-east-1a".into()],
            region: Vec::new(),
            aws_profile: None,
            name: Some("builder".into()),
            subnet: None,
            ssh_cidr: Some("192.0.2.3/32".into()),
            disk_gib: 200,
            disk_mbps: None,
            disk_iops: None,
            zfs_cache: false,
            spot: false,
            spot_max_price: None,
            json: true,
        }
    }

    #[test]
    fn spot_launch_inventory_and_destroy_cancel_request() {
        if fixture_child(
            "ec2::tests::spot_launch_inventory_and_destroy_cancel_request",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let root = mj_core::ec2_records::ec2_records_dir();
        let mut args = create_args();
        args.spot = true;
        args.spot_max_price = Some("1.23".into());
        create(args, &root).unwrap();
        let calls: Vec<Value> = fs::read_to_string(fixture.join("bin/calls"))
            .unwrap()
            .lines()
            .map(|l| serde_json::from_str(l).unwrap())
            .collect();
        let launch = calls
            .iter()
            .find(|c| c["operation"] == "run-instances")
            .unwrap();
        assert_eq!(
            launch["request"]["InstanceMarketOptions"]["MarketType"],
            "spot"
        );
        assert_eq!(
            launch["request"]["InstanceMarketOptions"]["SpotOptions"]["SpotInstanceType"],
            "one-time"
        );
        assert_eq!(
            launch["request"]["InstanceMarketOptions"]["SpotOptions"]["MaxPrice"],
            "1.23"
        );
        assert_eq!(
            launch["request"]["InstanceMarketOptions"]["SpotOptions"]["InstanceInterruptionBehavior"],
            "terminate"
        );
        assert!(
            launch["request"]["TagSpecifications"]
                .as_array()
                .unwrap()
                .iter()
                .any(|t| t["ResourceType"] == "spot-instances-request")
        );
        let (rows, _) = inventory(
            &ListArgs {
                aws: AwsArgs::default(),
                json: true,
            },
            &root,
        )
        .unwrap();
        assert_eq!(rows[0]["market"], "spot");
        assert_eq!(
            records(&root).unwrap()[0].spot_request_id.as_deref(),
            Some("sir-test")
        );
        fs::write(fixture.join("bin/hide-spot"), "").unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(!fixture.join("bin/spot.json").exists());
    }

    #[test]
    fn spot_lost_launch_response_is_cleanable_by_operation() {
        if fixture_child(
            "ec2::tests::spot_lost_launch_response_is_cleanable_by_operation",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        fs::write(bin.join("lost-launch-response"), "").unwrap();
        let mut args = create_args();
        args.spot = true;
        create(args, &root).unwrap_err();
        let record = records(&root).unwrap().pop().unwrap();
        assert!(record.spot && record.instance_id.is_none());
        let calls = fs::read_to_string(bin.join("calls")).unwrap();
        let launch: Value = calls
            .lines()
            .map(|l| serde_json::from_str::<Value>(l).unwrap())
            .find(|c| c["operation"] == "run-instances")
            .unwrap();
        assert!(
            launch["request"]["InstanceMarketOptions"]["SpotOptions"]
                .get("MaxPrice")
                .is_none()
        );
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: record.operation,
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(!bin.join("spot.json").exists());
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "terminated");
    }

    #[test]
    fn definitive_launch_rejections_remain_cleanable() {
        if fixture_child(
            "ec2::tests::definitive_launch_rejections_remain_cleanable",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        for spot in [false, true] {
            for code in ["UnauthorizedOperation", "InvalidParameterValue"] {
                fs::write(
                    bin.join("errors.json"),
                    serde_json::to_vec(
                        &json!([{"operation":"run-instances", "code":code, "message":"rejected"}]),
                    )
                    .unwrap(),
                )
                .unwrap();
                let mut args = create_args();
                args.spot = spot;
                create(args, &root).unwrap_err();
                let record = records(&root).unwrap().pop().unwrap();
                assert!(!record.launch_uncertain, "{code} spot={spot}");
                fs::remove_file(bin.join("errors.json")).unwrap();
                destroy(
                    DestroyArgs {
                        forget_uncertain: false,
                        host: record.operation,
                        aws: AwsArgs::default(),
                    },
                    &root,
                )
                .unwrap();
                assert!(!bin.join("group.json").exists() && !bin.join("key.json").exists());
            }
        }
    }

    #[test]
    fn uncertain_launch_retains_record_until_discovery_or_explicit_forget() {
        if fixture_child(
            "ec2::tests::uncertain_launch_retains_record_until_discovery_or_explicit_forget",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        // "tags" resolves the spot request by its tags, "instance" by the
        // request ID on an instance found only by client token.
        for mode in ["tags", "instance", "forget"] {
            let forget = mode == "forget";
            fs::write(bin.join("lost-launch-response"), "").unwrap();
            let mut args = create_args();
            args.spot = true;
            create(args, &root).unwrap_err();
            let record = records(&root).unwrap().pop().unwrap();
            fs::write(bin.join("hide-instances"), "").unwrap();
            fs::write(bin.join("hide-spot"), "").unwrap();
            let error = destroy(
                DestroyArgs {
                    forget_uncertain: false,
                    host: record.operation.clone(),
                    aws: AwsArgs::default(),
                },
                &root,
            )
            .unwrap_err();
            assert!(format!("{error:#}").contains("uncertain"));
            assert!(record.directory(&root).unwrap().exists());
            let (rows, _) = inventory(
                &ListArgs {
                    aws: AwsArgs::default(),
                    json: true,
                },
                &root,
            )
            .unwrap();
            assert_eq!(rows[0]["client_token"], record.operation);
            assert_eq!(rows[0]["state"], "uncertain launch");
            if mode == "instance" {
                fs::write(bin.join("hide-tagged"), "").unwrap();
                fs::remove_file(bin.join("hide-instances")).unwrap();
                // Termination is confirmed before a later step fails, so the
                // retry proceeds after EC2 stops listing the terminated VM.
                fs::write(bin.join("fail-group-delete"), "").unwrap();
                destroy(
                    DestroyArgs {
                        forget_uncertain: false,
                        host: record.operation.clone(),
                        aws: AwsArgs::default(),
                    },
                    &root,
                )
                .unwrap_err();
                assert!(!records(&root).unwrap()[0].launch_uncertain);
                fs::remove_file(bin.join("fail-group-delete")).unwrap();
                fs::write(bin.join("hide-instances"), "").unwrap();
            } else if mode == "tags" {
                fs::remove_file(bin.join("hide-spot")).unwrap();
                destroy(
                    DestroyArgs {
                        forget_uncertain: false,
                        host: record.operation.clone(),
                        aws: AwsArgs::default(),
                    },
                    &root,
                )
                .unwrap_err();
                assert!(records(&root).unwrap()[0].spot_request_resolved);
                assert!(!bin.join("spot.json").exists());
                fs::write(bin.join("hide-tagged"), "").unwrap();
                fs::remove_file(bin.join("hide-instances")).unwrap();
            } else {
                fs::remove_file(bin.join("hide-instances")).unwrap();
                fs::remove_file(bin.join("hide-spot")).unwrap();
            }
            destroy(
                DestroyArgs {
                    forget_uncertain: forget,
                    host: record.operation,
                    aws: AwsArgs::default(),
                },
                &root,
            )
            .unwrap();
            if mode == "instance" {
                fs::remove_file(bin.join("hide-instances")).unwrap();
                fs::remove_file(bin.join("hide-spot")).unwrap();
                assert!(!bin.join("spot.json").exists());
            }
            if !forget {
                fs::remove_file(bin.join("hide-tagged")).unwrap();
            }
            if forget {
                assert!(bin.join("spot.json").exists());
                fs::remove_file(bin.join("spot.json")).unwrap();
                fs::remove_file(bin.join("key.json")).unwrap();
                fs::remove_file(bin.join("group.json")).unwrap();
            }
            fs::remove_file(bin.join("instance.json")).unwrap();
            fs::remove_file(bin.join("lost-launch-response")).unwrap();
        }
    }

    #[test]
    fn destroy_retains_an_acknowledged_instance_ec2_does_not_list() {
        if fixture_child(
            "ec2::tests::destroy_retains_an_acknowledged_instance_ec2_does_not_list",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        create(create_args(), &root).unwrap();
        // RunInstances acknowledged i-test, but neither the operation tags nor
        // the instance ID are visible yet.
        fs::write(bin.join("hide-instances"), "").unwrap();
        let error = destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        assert!(
            format!("{error:#}").contains("not visible in EC2"),
            "{error:#}"
        );
        let record = records(&root).unwrap().pop().unwrap();
        assert!(record.instance_missing && !record.instance_terminated);
        assert!(record.directory(&root).unwrap().exists());
        assert!(bin.join("group.json").exists() && bin.join("key.json").exists());
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "running");
        let (rows, _) = inventory(
            &ListArgs {
                aws: AwsArgs::default(),
                json: true,
            },
            &root,
        )
        .unwrap();
        assert_eq!(rows[0]["state"], "instance not visible; retry destroy");

        // The next destroy falls back to the acknowledged instance ID while
        // the operation-tag inventory still lags.
        fs::remove_file(bin.join("hide-instances")).unwrap();
        fs::write(bin.join("hide-tagged"), "").unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(records(&root).unwrap().is_empty());
        assert!(!bin.join("group.json").exists() && !bin.join("key.json").exists());
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "terminated");
    }

    #[test]
    fn confirmed_termination_survives_ec2_dropping_the_instance_from_inventory() {
        if fixture_child(
            "ec2::tests::confirmed_termination_survives_ec2_dropping_the_instance_from_inventory",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        create(create_args(), &root).unwrap();
        // Termination succeeds, but a later cleanup step fails.
        fs::write(bin.join("fail-group-delete"), "").unwrap();
        let error = destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        assert!(format!("{error:#}").contains("in use"), "{error:#}");
        let record = records(&root).unwrap().pop().unwrap();
        assert!(record.instance_terminated && !record.instance_missing);
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "terminated");

        // EC2 stops listing the terminated instance; the saved confirmation,
        // not its inventory, must let the retry release the rest.
        fs::write(bin.join("hide-instances"), "").unwrap();
        fs::remove_file(bin.join("fail-group-delete")).unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(records(&root).unwrap().is_empty());
        assert!(!bin.join("group.json").exists() && !bin.join("key.json").exists());
    }

    #[test]
    fn forget_uncertain_accepts_an_instance_ec2_did_not_list() {
        if fixture_child(
            "ec2::tests::forget_uncertain_accepts_an_instance_ec2_did_not_list",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        create(create_args(), &root).unwrap();
        // Forget never bypasses a normal record for a visible running host.
        let error = destroy(
            DestroyArgs {
                forget_uncertain: true,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        assert!(format!("{error:#}").contains("did not list"), "{error:#}");

        fs::write(bin.join("hide-instances"), "").unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        destroy(
            DestroyArgs {
                forget_uncertain: true,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(records(&root).unwrap().is_empty());
        // The explicit escape hatch deletes only the local record and keys.
        assert!(bin.join("group.json").exists() && bin.join("key.json").exists());
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "running");
    }

    #[test]
    fn forget_uncertain_refuses_an_instance_ec2_lists_without_operation_tags() {
        if fixture_child(
            "ec2::tests::forget_uncertain_refuses_an_instance_ec2_lists_without_operation_tags",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        create(create_args(), &root).unwrap();
        fs::write(bin.join("hide-instances"), "").unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        assert!(records(&root).unwrap()[0].instance_missing);

        // The instance is visible by ID but its operation tags are not, so
        // cleanup still refuses to delete its key and configuration.
        fs::remove_file(bin.join("hide-instances")).unwrap();
        fs::write(bin.join("hide-tagged"), "").unwrap();
        fs::write(bin.join("untag-instance"), "").unwrap();
        let error = destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        assert!(
            format!("{error:#}").contains("restore its tags"),
            "{error:#}"
        );
        assert!(!records(&root).unwrap()[0].instance_missing);
        // Listing the instance again must revoke the prior missing evidence
        // that would otherwise let --forget-uncertain bypass cleanup.
        let error = destroy(
            DestroyArgs {
                forget_uncertain: true,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        assert!(format!("{error:#}").contains("did not list"), "{error:#}");
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "running");

        fs::remove_file(bin.join("hide-tagged")).unwrap();
        fs::remove_file(bin.join("untag-instance")).unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(records(&root).unwrap().is_empty());
    }

    #[test]
    fn forget_uncertain_rechecks_a_missing_instance_ec2_lists_again() {
        if fixture_child(
            "ec2::tests::forget_uncertain_rechecks_a_missing_instance_ec2_lists_again",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        create(create_args(), &root).unwrap();
        fs::write(bin.join("hide-instances"), "").unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        assert!(records(&root).unwrap()[0].instance_missing);

        // EC2 catches up after the failed destroy. Forget must not trust the
        // now-stale missing flag and drop a running VM's only local record.
        fs::remove_file(bin.join("hide-instances")).unwrap();
        let error = destroy(
            DestroyArgs {
                forget_uncertain: true,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        assert!(
            format!("{error:#}").contains("still lists instance"),
            "{error:#}"
        );
        assert!(!records(&root).unwrap().is_empty());
        assert!(bin.join("group.json").exists() && bin.join("key.json").exists());
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "running");

        // A normal destroy still terminates the instance and cleans up.
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(records(&root).unwrap().is_empty());
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "terminated");
    }

    #[test]
    fn records_written_before_absent_instance_retention_finish_cleanup() {
        if fixture_child(
            "ec2::tests::records_written_before_absent_instance_retention_finish_cleanup",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        create(create_args(), &root).unwrap();
        // Records from before the retention check have no launch window to
        // protect. The instance was terminated, and EC2 has forgotten it.
        let record = records(&root).unwrap().pop().unwrap();
        let path = record.directory(&root).unwrap().join("resources.json");
        let mut stored: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        stored
            .as_object_mut()
            .unwrap()
            .remove("launch_acknowledged");
        fs::write(&path, serde_json::to_vec_pretty(&stored).unwrap()).unwrap();
        let mut instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        instance["State"]["Name"] = json!("terminated");
        fs::write(
            bin.join("instance.json"),
            serde_json::to_vec(&instance).unwrap(),
        )
        .unwrap();
        fs::write(bin.join("hide-instances"), "").unwrap();

        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(records(&root).unwrap().is_empty());
        assert!(!bin.join("group.json").exists() && !bin.join("key.json").exists());
    }

    #[test]
    fn spot_capacity_refusals_try_next_zone() {
        if fixture_child("ec2::tests::spot_capacity_refusals_try_next_zone", None) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        for code in [
            "InsufficientInstanceCapacity",
            "CapacityNotAvailable",
            "capacity-not-available",
            "UnfulfillableCapacity",
            "unfulfillable",
        ] {
            fs::write(bin.join("errors.json"), serde_json::to_vec(&json!([{"operation":"run-instances", "zone":"us-east-1a", "code":code, "message":"capacity unavailable"}])).unwrap()).unwrap();
            let mut args = create_args();
            args.spot = true;
            args.zone.push("us-east-1b".into());
            create(args, &root).unwrap();
            let record = records(&root).unwrap().pop().unwrap();
            assert_eq!(record.attempts.len(), 2, "{code}");
            assert_eq!(record.attempts[1].zone.as_deref(), Some("us-east-1b"));
            destroy(
                DestroyArgs {
                    forget_uncertain: false,
                    host: "builder".into(),
                    aws: AwsArgs::default(),
                },
                &root,
            )
            .unwrap();
            fs::remove_file(bin.join("instance.json")).unwrap();
        }
        // AWS leaves a SpotMaxPriceTooLow request open, so it may still launch:
        // the search stops and keeps the uncertain record instead of advancing.
        fs::write(bin.join("errors.json"), serde_json::to_vec(&json!([{"operation":"run-instances", "zone":"us-east-1a", "code":"SpotMaxPriceTooLow", "message":"max price below the Spot price"}])).unwrap()).unwrap();
        let mut args = create_args();
        args.spot = true;
        args.zone.push("us-east-1b".into());
        let error = create(args, &root).unwrap_err();
        assert!(format!("{error:#}").contains("retained for inspection"));
        let record = records(&root).unwrap().pop().unwrap();
        assert_eq!(record.attempts.len(), 1);
        assert!(record.launch_uncertain);
    }

    #[test]
    fn spot_quota_refusals_skip_zones_but_try_next_type() {
        if fixture_child(
            "ec2::tests::spot_quota_refusals_skip_zones_but_try_next_type",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        for code in [
            "MaxSpotInstanceCountExceeded",
            "VcpuLimitExceeded",
            "InstanceLimitExceeded",
        ] {
            fs::write(bin.join("errors.json"), serde_json::to_vec(&json!([{"operation":"run-instances", "instance_type":"c8id.16xlarge", "code":code, "message":"quota exceeded"}])).unwrap()).unwrap();
            let mut args = create_args();
            args.spot = true;
            args.zone.push("us-east-1b".into());
            args.instance_type.push("m8id.8xlarge".into());
            create(args, &root).unwrap();
            let record = records(&root).unwrap().pop().unwrap();
            assert_eq!(record.attempts.len(), 2, "{code}");
            assert_eq!(
                record.attempts[1].instance_type.as_deref(),
                Some("m8id.8xlarge")
            );
            assert_eq!(record.attempts[1].zone.as_deref(), Some("us-east-1a"));
            destroy(
                DestroyArgs {
                    forget_uncertain: false,
                    host: "builder".into(),
                    aws: AwsArgs::default(),
                },
                &root,
            )
            .unwrap();
            fs::remove_file(bin.join("instance.json")).unwrap();
        }
    }

    #[test]
    fn ec2_create_requires_positive_container_defaults() {
        for (sizes, error) in [
            (
                vec!["--memory-gib", "32"],
                clap::error::ErrorKind::MissingRequiredArgument,
            ),
            (
                vec!["--cpus", "16"],
                clap::error::ErrorKind::MissingRequiredArgument,
            ),
            (
                vec!["--cpus", "0", "--memory-gib", "32"],
                clap::error::ErrorKind::ValueValidation,
            ),
            (
                vec!["--cpus", "16", "--memory-gib", "0"],
                clap::error::ErrorKind::ValueValidation,
            ),
        ] {
            let args = [
                "mj",
                "ec2",
                "create",
                "c8id.16xlarge",
                "--zone",
                "us-east-1a",
            ];
            assert_eq!(
                crate::Cli::try_parse_from(args.into_iter().chain(sizes))
                    .err()
                    .unwrap()
                    .kind(),
                error,
            );
        }
    }

    #[test]
    fn tune_applies_the_kernel_limits_to_an_existing_host() {
        if let Some(output) = fixture_output(
            "ec2::tests::tune_applies_the_kernel_limits_to_an_existing_host",
            None,
        ) {
            assert!(
                output.status.success(),
                "{}",
                String::from_utf8_lossy(&output.stderr)
            );
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        Config::update(|config| {
            config.machines.insert(
                MachineId::new("builder").unwrap(),
                Machine::Ssh {
                    ssh: SshConnection {
                        host: "192.0.2.7".into(),
                        user: Some("ubuntu".into()),
                        identity_file: None,
                        extra_args: Vec::new(),
                        os: Default::default(),
                    },
                    workspace_prefix: mj_core::config::DEFAULT_WORKSPACE_PREFIX.into(),
                    build_cache: None,
                },
            );
            Ok(())
        })
        .unwrap();
        tune(TuneArgs {
            host: "builder".into(),
        })
        .unwrap();
        let script = fs::read_to_string(fixture.join("tune-script")).unwrap();
        for sysctl in [
            "fs.inotify.max_user_instances = 8192",
            "fs.inotify.max_user_watches = 1048576",
            "user.max_inotify_instances = 8192",
            "kernel.keys.maxkeys = 4096",
            "kernel.keys.maxbytes = 409600",
        ] {
            assert!(script.contains(sysctl), "{sysctl}");
        }
        assert!(script.contains("sysctl --system"));
        let calls = fs::read_to_string(fixture.join("ssh-calls")).unwrap();
        assert!(calls.contains("sudo bash -s"), "{calls}");
        assert!(calls.contains("cat /proc/sys/fs/inotify/max_user_instances"));
        let error = tune(TuneArgs {
            host: "missing".into(),
        })
        .unwrap_err();
        assert!(error.to_string().contains("no ssh machine named"));
    }

    #[test]
    fn capacity_preferences_clean_refusals_skip_regions_and_preserve_inventory_history() {
        if let Some(output) = fixture_output(
            "ec2::tests::capacity_preferences_clean_refusals_skip_regions_and_preserve_inventory_history",
            None,
        ) {
            let stdout = String::from_utf8(output.stdout).unwrap();
            let start = stdout.find('{').expect("JSON create result");
            let host = serde_json::Deserializer::from_str(&stdout[start..])
                .into_iter::<Value>()
                .next()
                .unwrap()
                .unwrap();
            assert_eq!(host["region"], "us-west-2");
            assert_eq!(host["zone"], "us-west-2b");
            assert_eq!(host["instance_type"], "m8id.8xlarge");
            assert_eq!(host["zfs_cache"], false);
            assert_eq!(host["attempts"].as_array().unwrap().len(), 10);
            assert!(stdout.contains("VcpuLimitExceeded") && stdout.contains("OptInRequired"));
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        fs::write(bin.join("multi-region"), "").unwrap();
        // Hard-won: #1523: a deleted default subnet stopped the region-only search.
        fs::write(
            bin.join("missing-subnets.json"),
            r#"["us-west-1a","us-west-1b"]"#,
        )
        .unwrap();
        fs::write(bin.join("errors.json"), serde_json::to_vec(&json!([
            {"operation":"run-instances","region":"us-east-1","code":"VcpuLimitExceeded","message":"On-Demand Standard vCPU quota exceeded"},
            {"operation":"describe-instances","region":"us-east-2","code":"OptInRequired","message":"Region is not opted in"},
            {"operation":"run-instances","region":"us-west-2","instance_type":"c8id.16xlarge","zone":"us-west-2a","code":"InsufficientInstanceCapacity","message":"No capacity; suggested zones are hints"},
            {"operation":"run-instances","region":"us-west-2","instance_type":"c8id.16xlarge","zone":"us-west-2b","code":"Unsupported","message":"The requested instance type is not supported in this availability zone"}
        ])).unwrap()).unwrap();
        fs::write(
            bin.join("unoffered.json"),
            r#"[["us-west-2","m8id.8xlarge","us-west-2a"]]"#,
        )
        .unwrap();
        let cli = crate::Cli::try_parse_from([
            "mj",
            "--instance",
            "ec2-fixture",
            "ec2",
            "create",
            "--cpus",
            "16",
            "--memory-gib",
            "32",
            "--type",
            "c8id.16xlarge,m8id.8xlarge",
            "--zone",
            "us-east-1b",
            "--zone",
            "us-east-1a",
            "--region",
            "us-east-1,us-east-2,us-west-1",
            "--region",
            "us-west-2",
            "--name",
            "builder",
            "--ssh-cidr",
            "192.0.2.3/32",
            "--json",
        ])
        .unwrap();
        let Some(crate::Command::Ec2(Ec2Args {
            command: Ec2Command::Create(args),
        })) = cli.command
        else {
            panic!("expected EC2 create command");
        };
        create(*args, &root).unwrap();
        let record = records(&root).unwrap().pop().unwrap();
        assert_eq!(record.region, "us-west-2");
        assert_eq!(record.attempts.len(), 10);
        assert_eq!(record.attempts[0].outcome, "skipped_region");
        assert_eq!(record.attempts[1].outcome, "skipped_region");
        assert_eq!(record.attempts.last().unwrap().outcome, "created");
        let calls: Vec<Value> = fs::read_to_string(bin.join("calls"))
            .unwrap()
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect();
        let mut invariant_keys = std::collections::BTreeSet::new();
        for call in &calls {
            if matches!(
                call["operation"].as_str(),
                Some(
                    "get-caller-identity"
                        | "describe-instance-types"
                        | "get-parameter"
                        | "describe-images"
                )
            ) {
                let region = call["args"]
                    .as_array()
                    .unwrap()
                    .windows(2)
                    .find(|pair| pair[0] == "--region")
                    .map(|pair| pair[1].clone());
                assert!(
                    invariant_keys.insert(format!(
                        "{region:?}:{}:{}",
                        call["operation"], call["request"]
                    )),
                    "invariant lookup repeated across AZ retries: {call}"
                );
            }
        }
        let launches: Vec<_> = calls
            .iter()
            .filter(|call| call["operation"] == "run-instances")
            .collect();
        assert!(record.attempts[2..6].iter().all(|attempt| {
            attempt
                .reason
                .as_deref()
                .unwrap()
                .contains("no default subnet")
        }));
        assert!(!calls.iter().any(|call| {
            call["operation"] == "import-key-pair"
                && call["args"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .any(|arg| arg == "us-west-1")
        }));
        let placements: Vec<_> = launches
            .iter()
            .map(|call| {
                (
                    call["request"]["InstanceType"].as_str().unwrap(),
                    call["request"]["Placement"]["AvailabilityZone"]
                        .as_str()
                        .unwrap(),
                )
            })
            .collect();
        assert_eq!(
            placements,
            [
                ("c8id.16xlarge", "us-east-1b"),
                ("c8id.16xlarge", "us-west-2a"),
                ("c8id.16xlarge", "us-west-2b"),
                ("m8id.8xlarge", "us-west-2b"),
            ]
        );
        let tokens: std::collections::BTreeSet<_> = launches
            .iter()
            .map(|call| call["request"]["ClientToken"].as_str().unwrap())
            .collect();
        assert_eq!(
            tokens.len(),
            launches.len(),
            "different requests must never reuse AWS client tokens"
        );
        let (rows, complete) = inventory(
            &ListArgs {
                aws: AwsArgs::default(),
                json: true,
            },
            &root,
        )
        .unwrap();
        assert!(
            complete,
            "an explicitly disabled region does not hide usable inventory"
        );
        assert!(
            rows.iter()
                .any(|row| row["region"] == "us-east-2" && row["error"].is_string())
        );
        let winner = rows
            .iter()
            .find(|row| row["instance_id"] == "i-test")
            .unwrap();
        assert_eq!(winner["region"], "us-west-2");
        assert_eq!(winner["attempts"].as_array().unwrap().len(), 10);
        list(
            ListArgs {
                aws: AwsArgs::default(),
                json: false,
            },
            &root,
        )
        .unwrap();
        // Snapshot copies cached on the host die with it; another host's stay.
        let key = records(&root)
            .unwrap()
            .pop()
            .unwrap()
            .directory(&root)
            .unwrap()
            .join("id_ed25519");
        for (session, identity) in [
            ("destroyed-host", key.to_string_lossy().into_owned()),
            ("other-host", "/elsewhere/id_ed25519".to_owned()),
        ] {
            let host = format!(
                "ssh:{}",
                serde_json::to_string(&mj_core::targets::SshTarget {
                    destination: "ubuntu@192.0.2.9".into(),
                    ssh_args: vec!["-i".into(), identity],
                    os: Default::default(),
                })
                .unwrap()
            );
            mj_controller::database::record_host_snapshot_cache_entry(
                session,
                &host,
                "sha",
                "/cache/archive.hel.zip",
                &chrono::Utc::now().to_rfc3339(),
            )
            .unwrap();
        }
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        let cached: Vec<_> = mj_controller::database::list_all_host_snapshot_cache_entries()
            .unwrap()
            .into_iter()
            .map(|entry| entry.session_id)
            .collect();
        assert_eq!(cached, ["other-host"]);
        for region in ["us-east-1", "us-east-2", "us-west-1", "us-west-2"] {
            assert!(!bin.join(region).join("key.json").exists());
            assert!(!bin.join(region).join("group.json").exists());
        }
    }

    // Hard-won: #1523: destroy kept a superseded candidate record across its lock wait.
    #[test]
    fn destroy_resolves_a_replaced_target_record_after_taking_ownership() {
        if fixture_child(
            "ec2::tests::destroy_resolves_a_replaced_target_record_after_taking_ownership",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        fs::write(bin.join("fail-launch"), "").unwrap();
        create(create_args(), &root).unwrap_err();
        let superseded = records(&root).unwrap().pop().unwrap();
        let args = DestroyArgs {
            forget_uncertain: false,
            host: "builder".into(),
            aws: AwsArgs::default(),
        };
        let location = locate_host(&args, &root).unwrap();
        let old_operation = DestroyArgs {
            forget_uncertain: false,
            host: superseded.operation.clone(),
            aws: AwsArgs::default(),
        };
        let old_location = locate_host(&old_operation, &root).unwrap();
        // Drive the exact stale ordering: discovery, replacement under the
        // create lock, then destroy's ownership and current-record selection.
        fs::remove_file(bin.join("fail-launch")).unwrap();
        create(create_args(), &root).unwrap();
        assert!(!superseded.directory(&root).unwrap().exists());
        let current = records(&root).unwrap().pop().unwrap();
        assert_ne!(current.operation, superseded.operation);
        let error = destroy_located(old_operation, &root, old_location).unwrap_err();
        assert!(error.to_string().contains("no longer exists"));
        assert!(Config::load().unwrap().targets.contains_key("builder"));
        destroy_located(args, &root, location).unwrap();
        assert!(records(&root).unwrap().is_empty());
        assert!(!Config::load().unwrap().targets.contains_key("builder"));
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "terminated");
        assert!(!current.directory(&root).unwrap().exists());
        assert!(!bin.join("key.json").exists() && !bin.join("group.json").exists());
    }

    #[test]
    fn cleanup_failure_stops_capacity_fallback_and_retains_recovery_keys() {
        if fixture_child(
            "ec2::tests::cleanup_failure_stops_capacity_fallback_and_retains_recovery_keys",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        fs::write(bin.join("errors.json"), serde_json::to_vec(&json!([
            {"operation":"run-instances","code":"InsufficientInstanceCapacity","message":"No capacity"},
            {"operation":"delete-security-group","code":"UnauthorizedOperation","message":"Cleanup refused"}
        ])).unwrap()).unwrap();
        let mut args = create_args();
        args.zone.push("us-east-1b".into());
        let error = create(args, &root).unwrap_err();
        assert!(format!("{error:#}").contains("refusal cleanup failed"));
        let record = records(&root).unwrap().pop().unwrap();
        assert_eq!(record.state, RecordState::Active);
        assert!(format!("{error:#}").contains(&record.operation));
        assert!(record.directory(&root).unwrap().join("id_ed25519").exists());
        assert!(bin.join("key.json").exists() && bin.join("group.json").exists());
        let calls = fs::read_to_string(bin.join("calls")).unwrap();
        assert_eq!(
            calls
                .lines()
                .filter(
                    |line| serde_json::from_str::<Value>(line).unwrap()["operation"]
                        == "run-instances"
                )
                .count(),
            1
        );
        fs::remove_file(bin.join("errors.json")).unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: record.operation,
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(records(&root).unwrap().is_empty());
    }

    #[test]
    fn uncertain_launch_and_errors_after_acceptance_never_launch_another_candidate() {
        if fixture_child(
            "ec2::tests::uncertain_launch_and_errors_after_acceptance_never_launch_another_candidate",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        for uncertain in [true, false] {
            if uncertain {
                fs::write(bin.join("lost-launch-response"), "").unwrap();
            } else {
                fs::write(bin.join("errors.json"), r#"[{"operation":"wait instance-running","code":"InsufficientInstanceCapacity","message":"An error after the launch was accepted"}]"#).unwrap();
            }
            let mut args = create_args();
            args.zone.push("us-east-1b".into());
            let error = create(args, &root).unwrap_err();
            assert!(format!("{error:#}").contains("retained for inspection"));
            let record = records(&root).unwrap().pop().unwrap();
            assert_eq!(record.instance_id.is_none(), uncertain);
            assert!(record.directory(&root).unwrap().join("id_ed25519").exists());
            let calls: Vec<Value> = fs::read_to_string(bin.join("calls"))
                .unwrap()
                .lines()
                .map(|line| serde_json::from_str(line).unwrap())
                .collect();
            assert_eq!(
                calls
                    .iter()
                    .filter(|call| call["operation"] == "run-instances")
                    .count(),
                if uncertain { 1 } else { 2 }
            );
            fs::remove_file(bin.join(if uncertain {
                "lost-launch-response"
            } else {
                "errors.json"
            }))
            .unwrap();
            destroy(
                DestroyArgs {
                    forget_uncertain: false,
                    host: record.operation,
                    aws: AwsArgs::default(),
                },
                &root,
            )
            .unwrap();
            assert!(records(&root).unwrap().is_empty());
        }
    }

    #[test]
    fn aws_cli_contract_preserves_configuration_and_keys_until_termination_succeeds() {
        if fixture_child(
            "ec2::tests::aws_cli_contract_preserves_configuration_and_keys_until_termination_succeeds",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        fs::write(
            bin.join("ebs-settings"),
            r#"{"VolumeSize":512,"Throughput":500,"Iops":12000}"#,
        )
        .unwrap();
        let cli = crate::Cli::try_parse_from([
            "mj",
            "--instance",
            "ec2-fixture",
            "ec2",
            "create",
            "c8id.16xlarge",
            "--cpus",
            "16",
            "--memory-gib",
            "32",
            "--zone",
            "us-east-1a",
            "--name",
            "builder",
            "--ssh-cidr",
            "192.0.2.3/32",
            "--disk-gib",
            "512",
            "--disk-mbps",
            "500",
            "--disk-iops",
            "12000",
            "--json",
        ])
        .unwrap();
        let Some(crate::Command::Ec2(Ec2Args {
            command: Ec2Command::Create(args),
        })) = cli.command
        else {
            panic!("expected EC2 create command");
        };
        create(*args, &root).unwrap();
        assert!(bin.join("image-ready").exists());
        let pulled: Vec<String> =
            serde_json::from_slice(&fs::read(bin.join("image-pull-args")).unwrap()).unwrap();
        assert_eq!(
            pulled,
            [
                "pull",
                "--platform=linux/amd64",
                mj_core::config::DEFAULT_SESSION_IMAGE
            ]
        );

        let calls = fs::read_to_string(bin.join("calls")).unwrap();
        let launch: Value = calls
            .lines()
            .map(|l| serde_json::from_str::<Value>(l).unwrap())
            .find(|c| c["operation"] == "run-instances")
            .unwrap();
        assert!(launch["request"].get("InstanceMarketOptions").is_none());
        assert!(
            !launch["request"]["TagSpecifications"]
                .as_array()
                .unwrap()
                .iter()
                .any(|t| t["ResourceType"] == "spot-instances-request")
        );
        let record = records(&root).unwrap().pop().unwrap();
        let mut legacy = serde_json::to_value(&record).unwrap();
        assert!(legacy.get("spot").is_none());
        legacy.as_object_mut().unwrap().remove("state");
        legacy.as_object_mut().unwrap().remove("attempts");
        fs::write(
            record.directory(&root).unwrap().join("resources.json"),
            serde_json::to_vec(&legacy).unwrap(),
        )
        .unwrap();
        // Hard-won: #1481: a terminated VM with the same target blocked teardown.
        fs::write(bin.join("historical"), "").unwrap();
        let before = Config::load().unwrap();
        let Some(Machine::Ssh {
            ssh, build_cache, ..
        }) = before.machines.get("builder")
        else {
            panic!("missing SSH machine");
        };
        assert_eq!(ssh.host, "192.0.2.7");
        assert_eq!(
            build_cache
                .as_ref()
                .and_then(|cache| cache.directory.as_deref()),
            Some(Path::new("/mnt/ebs/mbx"))
        );
        assert!(fixture.join("remote-home").join(".local/bin/mbx").is_file());
        assert!(matches!(
            before.targets.get("builder"),
            Some(TargetTemplate::SshPodman { container, .. })
                if container.cpus.as_deref() == Some("16") && container.memory.as_deref() == Some("32g")
        ));
        // A concurrent, unrelated editor change must survive destruction.
        Config::update(|config| {
            config.machines.insert(
                MachineId::new("other").unwrap(),
                Machine::Ssh {
                    ssh: SshConnection {
                        host: "other.example".into(),
                        user: None,
                        identity_file: None,
                        extra_args: vec![],
                        os: Default::default(),
                    },
                    workspace_prefix: "workspaces".into(),
                    build_cache: None,
                },
            );
            Ok(())
        })
        .unwrap();
        fs::write(bin.join("account"), "999999999999").unwrap();
        let wrong_account = destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: "builder".into(),
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap_err();
        assert!(
            wrong_account
                .to_string()
                .contains("differs from the host's account")
        );
        assert!(record.directory(&root).unwrap().join("id_ed25519").exists());
        fs::remove_file(bin.join("account")).unwrap();
        fs::write(bin.join("fail-terminate"), "").unwrap();
        let destroy_args = || DestroyArgs {
            forget_uncertain: false,
            host: "builder".into(),
            aws: AwsArgs::default(),
        };
        assert!(
            destroy(destroy_args(), &root)
                .unwrap_err()
                .to_string()
                .contains("terminate-instances")
        );
        assert!(Config::load().unwrap().targets.contains_key("builder"));
        assert!(record.directory(&root).unwrap().join("id_ed25519").exists());
        assert!(
            bin.join("key.json").exists()
                && bin.join("group.json").exists()
                && bin.join("address.json").exists()
        );
        fs::remove_file(bin.join("fail-terminate")).unwrap();
        destroy(destroy_args(), &root).unwrap();
        let after = Config::load().unwrap();
        assert!(!after.machines.contains_key("builder") && !after.targets.contains_key("builder"));
        assert!(after.machines.contains_key("other"));
        assert!(!record.directory(&root).unwrap().exists());
        assert!(
            !bin.join("key.json").exists()
                && !bin.join("group.json").exists()
                && !bin.join("address.json").exists()
        );
        let calls: Vec<Value> = fs::read_to_string(bin.join("calls"))
            .unwrap()
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect();
        let terminated = calls
            .iter()
            .rposition(|c| c["operation"] == "wait instance-terminated")
            .unwrap();
        let removed = calls
            .iter()
            .position(|c| c["operation"] == "delete-security-group")
            .unwrap();
        assert!(terminated < removed);
    }

    #[test]
    fn nitro_create_uses_enclave_ami_and_verified_bootstrap_before_registration() {
        if fixture_child(
            "ec2::tests::nitro_create_uses_enclave_ami_and_verified_bootstrap_before_registration",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        fs::write(fixture.join("parallel-pulls"), "").unwrap();
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        fs::write(bin.join("nitro"), "").unwrap();
        let bundle_image = "ghcr.io/example/project:built";
        Config::update(|config| {
            config.bundles.insert(
                "app".into(),
                mj_core::config::ProjectBundle {
                    primary_repo: "app".into(),
                    repositories: vec![mj_core::config::ProjectRepository {
                        id: "app".into(),
                        github: Some("example/app".into()),
                        destination: "app".into(),
                        ..Default::default()
                    }],
                },
            );
            config.images.bundles.insert(
                "app".into(),
                std::collections::BTreeMap::from([("linux/amd64".into(), bundle_image.into())]),
            );
            Ok(())
        })
        .unwrap();
        let worker = fixture
            .join("remote-home")
            .join(mj_core::targets::MICROVM_ENGINE_WORKER);
        fs::create_dir_all(worker.parent().unwrap()).unwrap();
        fs::copy(mj_core::test_hooks::fake_worker_dispatcher(), &worker).unwrap();
        let cli = crate::Cli::try_parse_from([
            "mj",
            "--instance",
            "ec2-fixture",
            "ec2",
            "create",
            "c8id.16xlarge",
            "--cpus",
            "16",
            "--memory-gib",
            "32",
            "--runtime",
            "nitro",
            "--zone",
            "us-east-1a",
            "--ssh-cidr",
            "192.0.2.3/32",
            "--name",
            "builder",
            "--mbx-remote",
            "s3://fixture-cache/nitro/mbx",
            "--mbx-remote-region",
            "us-west-2",
        ])
        .unwrap();
        let Some(crate::Command::Ec2(Ec2Args {
            command: Ec2Command::Create(args),
        })) = cli.command
        else {
            panic!("expected EC2 create command");
        };
        create(*args, &root).unwrap();

        let calls: Vec<Value> = fs::read_to_string(bin.join("calls"))
            .unwrap()
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect();
        let iam_calls: Vec<_> = calls
            .iter()
            .filter(|call| {
                call["args"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .any(|arg| arg == "iam")
            })
            .collect();
        assert_eq!(
            iam_calls
                .iter()
                .map(|call| call["operation"].as_str().unwrap())
                .collect::<Vec<_>>(),
            [
                "get-role",
                "create-role",
                "put-role-policy",
                "get-instance-profile",
                "create-instance-profile",
                "add-role-to-instance-profile",
                "get-instance-profile"
            ],
        );
        let name = "mjolnir-nitro-mbx-c32e5a4f";
        assert_eq!(iam_calls[1]["request"]["RoleName"], name);
        assert_eq!(
            iam_calls[5]["request"],
            json!({"InstanceProfileName": name, "RoleName": name})
        );
        let policy: Value =
            serde_json::from_str(iam_calls[2]["request"]["PolicyDocument"].as_str().unwrap())
                .unwrap();
        assert_eq!(
            policy["Statement"],
            json!([
                {"Effect":"Allow", "Action":"s3:GetObject", "Resource":"arn:aws:s3:::fixture-cache/nitro/mbx/*"},
                {"Effect":"Allow", "Action":"s3:ListBucket", "Resource":"arn:aws:s3:::fixture-cache"},
            ])
        );
        let launches: Vec<_> = calls
            .iter()
            .filter(|call| call["operation"] == "run-instances")
            .collect();
        assert_eq!(launches.len(), 2);
        assert_eq!(launches[0]["request"], launches[1]["request"]);
        let launch = launches[1];
        assert_eq!(
            launch["request"]["IamInstanceProfile"],
            json!({"Name": name})
        );
        assert_eq!(
            launch["request"]["MetadataOptions"]["HttpPutResponseHopLimit"],
            1
        );
        assert_eq!(launch["request"]["EnclaveOptions"]["Enabled"], true);
        let bootstrap = String::from_utf8(
            base64::engine::general_purpose::STANDARD
                .decode(launch["request"]["UserData"].as_str().unwrap())
                .unwrap(),
        )
        .unwrap();
        assert!(
            bootstrap.contains("1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd")
        );
        assert!(bootstrap.contains("nitro_enclaves.mempool=95%-1G"));
        assert!(
            !calls
                .iter()
                .any(|call| call["operation"] == "describe-images")
        );
        assert_eq!(
            fs::read_dir(fixture.join("remote-home/pull-barrier"))
                .unwrap()
                .filter_map(Result::ok)
                .filter(|entry| entry.path().extension().is_some_and(|ext| ext == "done"))
                .count(),
            2,
            "both image pulls must pass the rendezvous concurrently"
        );
        let ssh_calls = fs::read_to_string(fixture.join("ssh-calls")).unwrap();
        assert!(ssh_calls.contains("ec2-user@192.0.2.1"));
        assert!(ssh_calls.contains("ec2-user@192.0.2.7"));
        for image in [mj_core::config::DEFAULT_SESSION_IMAGE, bundle_image] {
            let expected = format!("'pull' '--platform=linux/amd64' '{image}'");
            assert!(
                ssh_calls
                    .lines()
                    .any(|line| line.contains("microvm") && line.contains(&expected)),
                "{ssh_calls}"
            );
        }
        let record = records(&root).unwrap().pop().unwrap();
        assert_eq!(record.instance_id.as_deref(), Some("i-test"));
        let config = Config::load().unwrap();
        let cache = config.machines["builder"].build_cache().unwrap();
        assert_eq!(
            cache.remote.as_deref(),
            Some("s3://fixture-cache/nitro/mbx")
        );
        assert_eq!(cache.remote_region.as_deref(), Some("us-west-2"));
        assert!(matches!(
            config.targets.get("builder"),
            Some(TargetTemplate::SshNitro { container, .. })
                if container.cpus.as_deref() == Some("16") && container.memory.as_deref() == Some("32g")
        ));
        assert!(
            calls
                .iter()
                .any(|call| call["operation"] == "allocate-address")
        );
        assert!(
            calls
                .iter()
                .any(|call| call["operation"] == "associate-address")
        );
    }

    #[test]
    fn podman_preload_and_worker_prestage_overlap() {
        if fixture_child(
            "ec2::tests::podman_preload_and_worker_prestage_overlap",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        fs::write(fixture.join("parallel-podman"), "").unwrap();
        let root = mj_core::ec2_records::ec2_records_dir();
        create(create_args(), &root).unwrap();
        assert!(fixture.join("remote-home/worker-started").exists());
        assert!(
            fixture.join("bin/image-ready").exists(),
            "image pull must pass the rendezvous"
        );
        let binaries = fixture.join("remote-home/.local/share/hel/workers/worker-binaries");
        assert!(
            fs::read_dir(binaries)
                .unwrap()
                .any(|entry| entry.unwrap().path().join("hel").exists()),
            "worker prestage must publish successfully after the rendezvous"
        );
        let record = records(&root).unwrap().pop().unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: record.operation,
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
    }

    #[test]
    fn mbx_upload_failure_removes_unpublished_staging() {
        if fixture_child(
            "ec2::tests::mbx_upload_failure_removes_unpublished_staging",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        fs::write(fixture.join("fail-mbx-upload"), "").unwrap();
        let root = mj_core::ec2_records::ec2_records_dir();
        let error = create(create_args(), &root).unwrap_err();
        assert!(format!("{error:#}").contains("upload the pinned mbx binary"));
        let files: Vec<_> = fs::read_dir(fixture.join("remote-home/.local/bin"))
            .unwrap()
            .map(|entry| entry.unwrap().file_name())
            .collect();
        assert!(
            files.is_empty(),
            "failed uploads must remove their temporary file: {files:?}"
        );
        let record = records(&root).unwrap().pop().unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: record.operation,
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
    }

    #[test]
    fn bootstrap_failure_waits_for_running_and_defers_eip_until_cloud_init_finishes() {
        if fixture_child(
            "ec2::tests::bootstrap_failure_waits_for_running_and_defers_eip_until_cloud_init_finishes",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        fs::write(fixture.join("bin/cloud-init"), "#!/bin/sh\nexit 1\n").unwrap();
        let root = mj_core::ec2_records::ec2_records_dir();
        let error = create(create_args(), &root).unwrap_err();
        assert!(format!("{error:#}").contains("retained for inspection"));
        let address = fixture.join("bin/address.json");
        assert!(
            !address.exists(),
            "EIP must not be associated before cloud-init finishes downloading packages"
        );
        let calls: Vec<Value> = fs::read_to_string(fixture.join("bin/calls"))
            .unwrap()
            .lines()
            .map(|line| serde_json::from_str(line).unwrap())
            .collect();
        let operations: Vec<_> = calls
            .iter()
            .filter_map(|call| call["operation"].as_str())
            .collect();
        assert!(operations.contains(&"wait instance-running"));
        assert!(!operations.contains(&"wait instance-status-ok"));
        assert!(!operations.contains(&"allocate-address"));
        assert!(!operations.contains(&"associate-address"));
        let ssh_calls = fs::read_to_string(fixture.join("ssh-calls")).unwrap();
        assert!(ssh_calls.contains("@192.0.2.1"));
        assert!(
            ssh_calls.contains("IdentitiesOnly=yes") && ssh_calls.contains("UserKnownHostsFile=")
        );
        let record = records(&root).unwrap().pop().unwrap();
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: record.operation,
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
    }

    #[test]
    fn refused_launch_is_cleaned_and_history_does_not_block_another_create() {
        if fixture_child(
            "ec2::tests::refused_launch_is_cleaned_and_history_does_not_block_another_create",
            None,
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        fs::write(bin.join("nvme"), "").unwrap();
        fs::write(bin.join("fail-launch"), "").unwrap();
        let error = create(create_args(), &root).unwrap_err();
        assert!(format!("{error:#}").contains("all refused attempts were cleaned up"));
        let record = records(&root).unwrap().pop().unwrap();
        assert_eq!(record.state, RecordState::CleanedUp);
        assert!(
            record.attempts[0]
                .reason
                .as_deref()
                .unwrap()
                .contains("InsufficientInstanceCapacity")
        );
        assert!(!record.directory(&root).unwrap().join("id_ed25519").exists());
        assert!(!bin.join("key.json").exists() && !bin.join("group.json").exists());
        // The history survives, but does not force a manual destroy before retry.
        create(create_args(), &root).unwrap_err();
        assert_eq!(records(&root).unwrap().len(), 1);
        let record = records(&root).unwrap().pop().unwrap();
        assert!(!Config::load().unwrap().targets.contains_key("builder"));
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: record.operation,
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(records(&root).unwrap().is_empty());
        assert!(
            !fs::read_to_string(bin.join("calls"))
                .unwrap()
                .contains("terminate-instances")
        );
        assert!(!bin.join("key.json").exists() && !bin.join("group.json").exists());
    }

    // Hard-won: 0703826: an optional image-pull failure stranded a ready, billable VM.
    #[test]
    fn ssh_setup_selects_existing_service_unit() {
        use std::os::unix::fs::PermissionsExt;

        let setup = include_str!("ec2_sshd.sh")
            .split("# OpenSSH defaults (MaxSessions")
            .next()
            .unwrap();
        for (available, succeeds) in [("ssh.service", true), ("sshd.service", true), ("", false)] {
            let directory = tempfile::tempdir().unwrap();
            let systemctl = directory.path().join("systemctl");
            fs::write(
                &systemctl,
                "#!/bin/sh\nif [ \"$1\" = cat ]; then [ \"$2\" = \"$MJ_SSH_UNIT\" ]; else echo \"$*\" >> \"$MJ_SYSTEMCTL_LOG\"; fi\n",
            )
            .unwrap();
            fs::set_permissions(&systemctl, fs::Permissions::from_mode(0o700)).unwrap();
            let output = Command::new("/bin/sh")
                .arg("-c")
                .arg(setup)
                .env("PATH", directory.path())
                .env("MJ_SSH_UNIT", available)
                .env("MJ_SYSTEMCTL_LOG", directory.path().join("calls"))
                .output()
                .unwrap();
            assert_eq!(output.status.success(), succeeds);
            if succeeds {
                assert_eq!(
                    fs::read_to_string(directory.path().join("calls")).unwrap(),
                    format!("start {available}\n")
                );
            } else {
                assert!(
                    String::from_utf8_lossy(&output.stderr)
                        .contains("Neither ssh.service nor sshd.service exists")
                );
            }
        }
    }

    #[test]
    fn podman_storage_scripts_give_ubuntu_parent_directories_before_subdirectories() {
        // `install -d -o ubuntu .../.config/x` makes a missing ~/.config root-owned; the
        // user-owned parent must be created first or mbx setup/install cannot write beside it.
        for (script_name, body) in [
            ("ec2_zfs.sh", include_str!("ec2_zfs.sh")),
            ("ec2_ebs_podman.sh", include_str!("ec2_ebs_podman.sh")),
        ] {
            let lines: Vec<&str> = body.lines().map(str::trim).collect();
            for parent_dir in ["/home/ubuntu/.config", "/home/ubuntu/.local"] {
                let child_prefix = format!("{parent_dir}/");
                let first_child = lines
                    .iter()
                    .position(|line| line.contains(&child_prefix))
                    .unwrap_or_else(|| panic!("{script_name} writes under {parent_dir}"));
                let expected = format!("install -d -o ubuntu -g ubuntu {parent_dir}");
                let parent = lines
                    .iter()
                    .position(|line| *line == expected)
                    .unwrap_or_else(|| {
                        panic!("{script_name} creates {parent_dir} owned by ubuntu")
                    });
                assert!(
                    parent < first_child,
                    "{script_name}: {parent_dir} must be created before {:?}",
                    lines[first_child]
                );
            }
        }
    }

    // Runs the host's setup script with the local Bash. The script uses
    // `mapfile`, which the Bash 3.2 that macOS ships does not have.
    #[cfg(target_os = "linux")]
    #[test]
    fn ebs_setup_selects_non_root_ebs_across_nvme_reordering_and_guards_signatures() {
        use std::os::unix::fs::PermissionsExt;

        let directory = tempfile::tempdir().unwrap();
        let root = directory.path();
        let bin = root.join("bin");
        let dev = root.join("dev");
        let by_id = dev.join("disk/by-id");
        let fstab = root.join("fstab");
        fs::create_dir_all(&bin).unwrap();
        fs::create_dir_all(&by_id).unwrap();
        fs::write(&fstab, "# /tmp and /mnt/ebs comments must not suppress entries\nLABEL=cloudimg-rootfs / ext4 defaults 0 1\n").unwrap();
        // Out-of-order Nitro enumeration: nvme0n1 is the secondary EBS disk,
        // nvme1n1 backs /, and nvme2n1 is a local NVMe instance-store SSD.
        for disk in ["nvme0n1", "nvme0n1p1", "nvme1n1", "nvme2n1"] {
            fs::write(dev.join(disk), "").unwrap();
        }
        for (disk, alias) in [
            ("nvme0n1", "nvme-Amazon_Elastic_Block_Store_vol01"),
            ("nvme0n1", "nvme-Amazon_Elastic_Block_Store_vol01_1"),
            ("nvme0n1p1", "nvme-Amazon_Elastic_Block_Store_vol01-part1"),
            ("nvme1n1", "nvme-Amazon_Elastic_Block_Store_vol02"),
            ("nvme2n1", "nvme-Amazon_EC2_NVMe_Instance_Storage_AWS01"),
        ] {
            std::os::unix::fs::symlink(dev.join(disk), by_id.join(alias)).unwrap();
        }
        for (tool, body) in [
            ("udevadm", "#!/bin/sh\nexit 0\n"),
            (
                "findmnt",
                "#!/bin/sh\nprintf '%s/nvme1n1p1\\n' \"$MJ_TEST_DEV\"\n",
            ),
            ("lsblk", "#!/bin/sh\nprintf 'nvme1n1\\n'\n"),
            (
                "zpool",
                r#"#!/bin/sh
set -eu
case "$1" in
    list) test -f "$MJ_TEST_STATE/imported" ;;
    create)
        printf '%s\n' "$*" >> "$MJ_TEST_STATE/create-calls"
        touch "$MJ_TEST_STATE/imported"
        ;;
    import)
        test -f "$MJ_TEST_STATE/exported"
        printf '%s\n' "$*" > "$MJ_TEST_STATE/import-call"
        touch "$MJ_TEST_STATE/imported"
        ;;
    *) exit 2 ;;
esac
"#,
            ),
            (
                "wipefs",
                "#!/bin/sh\ncat \"$MJ_TEST_STATE/signatures\" 2>/dev/null || true\n",
            ),
        ] {
            let path = bin.join(tool);
            fs::write(&path, body).unwrap();
            fs::set_permissions(&path, fs::Permissions::from_mode(0o700)).unwrap();
        }
        let state = root.join("state");
        fs::create_dir(&state).unwrap();
        let pool_setup =
            include_str!("ec2_zpool.sh").replace("/usr/local/sbin", bin.to_str().unwrap());
        let ebs_setup = include_str!("ec2_ebs.sh");
        let (pool, _) = ebs_setup.split_once("mountpoint -q /mnt/ebs").unwrap();
        let pool = pool
            .replace("/dev/", &format!("{}/", dev.display()))
            .replace("/usr/local/sbin", bin.to_str().unwrap())
            .replace("mkdir -p /mnt/ebs", "")
            .replace("/etc/fstab", fstab.to_str().unwrap());
        let fstab_tail = include_str!("ec2_ebs.sh")
            .split("cp -a /home/ubuntu/. /mnt/ebs/ubuntu/\nfi\n")
            .nth(1)
            .unwrap()
            .split("install -d /etc/systemd/system")
            .next()
            .unwrap()
            .replace("/etc/fstab", fstab.to_str().unwrap());
        let combined = format!("set -euo pipefail\n{pool_setup}\n{pool}\n{fstab_tail}\n");
        let mut paths = vec![bin];
        paths.extend(std::env::split_paths(&std::env::var_os("PATH").unwrap()));
        let run_script = || {
            Command::new("bash")
                .args(["-c", &combined])
                .env("PATH", std::env::join_paths(&paths).unwrap())
                .env("MJ_TEST_DEV", &dev)
                .env("MJ_TEST_STATE", &state)
                .output()
                .unwrap()
        };

        // Foreign signatures refuse formatting instead of overwriting data.
        fs::write(state.join("signatures"), "LVM2_member\n").unwrap();
        let refused = run_script();
        assert!(!refused.status.success());
        assert!(
            String::from_utf8_lossy(&refused.stderr).contains("Refusing to format"),
            "{}",
            String::from_utf8_lossy(&refused.stderr)
        );
        assert!(!state.join("create-calls").exists());

        // Use the stable volume link for the pool even when the data disk enumerates first.
        fs::remove_file(state.join("signatures")).unwrap();
        let first = run_script();
        assert!(
            first.status.success(),
            "{}",
            String::from_utf8_lossy(&first.stderr)
        );
        assert_eq!(
            fs::read_to_string(state.join("create-calls")).unwrap(),
            format!(
                "create -o ashift=12 -O compression=lz4 -O recordsize=128K -O xattr=sa -O dnodesize=auto -O atime=on -O relatime=on -m legacy mjebs {}/nvme-Amazon_Elastic_Block_Store_vol01\n",
                by_id.display()
            )
        );

        // An imported pool is reused even when the disk has ZFS signatures.
        fs::write(state.join("signatures"), "gpt\n").unwrap();
        let imported = run_script();
        assert!(imported.status.success(), "{imported:?}");
        assert!(!state.join("import-call").exists());

        // An exported pool can be recovered through the same EBS volume link.
        fs::remove_file(state.join("imported")).unwrap();
        fs::write(state.join("exported"), "").unwrap();
        let reimported = run_script();
        assert!(reimported.status.success(), "{reimported:?}");
        let volume = by_id.join("nvme-Amazon_Elastic_Block_Store_vol01");
        assert_eq!(
            fs::read_to_string(state.join("import-call")).unwrap(),
            format!("import -N -d {0} -d {0}-part1 mjebs\n", volume.display())
        );
        assert_eq!(
            fs::read_to_string(state.join("create-calls"))
                .unwrap()
                .lines()
                .count(),
            1
        );
        let fstab_lines: Vec<_> = fs::read_to_string(&fstab)
            .unwrap()
            .lines()
            .filter(|line| !line.starts_with('#'))
            .map(str::to_owned)
            .collect();
        assert_eq!(
            fstab_lines,
            [
                "LABEL=cloudimg-rootfs / ext4 defaults 0 1",
                "mjebs /mnt/ebs zfs defaults,x-systemd.requires=zfs-import.target 0 0",
                "/mnt/ebs/tmp /tmp none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0",
                "/mnt/ebs/ubuntu /home/ubuntu none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0",
            ]
        );
    }

    #[test]
    fn image_download_failure_warns_and_registers_the_usable_host() {
        if fixture_child(
            "ec2::tests::image_download_failure_warns_and_registers_the_usable_host",
            Some("Warning: dev image predownload failed"),
        ) {
            return;
        }
        let fixture = PathBuf::from(std::env::var_os("MJ_EC2_FIXTURE_CHILD").unwrap());
        let bin = fixture.join("bin");
        let root = mj_core::ec2_records::ec2_records_dir();
        fs::write(bin.join("nvme"), "").unwrap();
        fs::write(bin.join("fail-image-pull"), "").unwrap();
        create(create_args(), &root).unwrap();
        assert!(!bin.join("image-ready").exists());
        let record = records(&root).unwrap().pop().unwrap();
        assert_eq!(record.instance_id.as_deref(), Some("i-test"));
        assert!(record.directory(&root).unwrap().join("id_ed25519").exists());
        let config = Config::load().unwrap();
        let Some(Machine::Ssh { build_cache, .. }) = config.machines.get("builder") else {
            panic!("missing SSH machine");
        };
        assert_eq!(
            build_cache
                .as_ref()
                .and_then(|cache| cache.directory.as_deref()),
            Some(Path::new("/mnt/nvme/mbx"))
        );
        assert!(matches!(
            config.targets.get("builder"),
            Some(TargetTemplate::SshPodman { container, .. })
                if container.cpus.as_deref() == Some("16") && container.memory.as_deref() == Some("32g")
        ));
        destroy(
            DestroyArgs {
                forget_uncertain: false,
                host: record.operation,
                aws: AwsArgs::default(),
            },
            &root,
        )
        .unwrap();
        assert!(records(&root).unwrap().is_empty());
        let instance: Value =
            serde_json::from_slice(&fs::read(bin.join("instance.json")).unwrap()).unwrap();
        assert_eq!(instance["State"]["Name"], "terminated");
    }
}
