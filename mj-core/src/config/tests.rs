use super::*;

/// R4-6: `[targets.x] kind = "podman"` without `image` stopped the daemon
/// from starting ("missing field `image`"), and `extra_run_args`, which is not
/// a target setting, was accepted without a word.
// Hard-won: 412f0adc: a missing container image stopped daemon startup and unknown config keys vanished silently
#[test]
fn a_container_target_without_an_image_uses_the_default_and_names_unknown_keys() {
    for kind in ["podman", "docker"] {
        let config: Config = toml::from_str(&format!(
            "version = {CONFIG_VERSION}\n[targets.r4-{kind}]\nkind = \"{kind}\"\n\
             extra_run_args = [\"--network=host\"]\n"
        ))
        .unwrap_or_else(|error| panic!("{kind}: {error:#}"));
        let (TargetTemplate::LocalPodman { container } | TargetTemplate::LocalDocker { container }) =
            &config.targets[&format!("r4-{kind}")]
        else {
            panic!("{kind} changed kind")
        };
        assert_eq!(container.image, DEFAULT_SESSION_IMAGE);
    }

    let table = serde_json::json!({
        "kind": "podman", "image": "a:1", "machine": "local", "pull_policy": "never",
        "platform": "linux/amd64", "cpus": "2", "memory": "4g", "environment": {},
        "workspace_storage": {"kind": "container-layer"}, "extra_run_args": ["--network=host"],
    });
    let table = table.as_object().unwrap();
    assert_eq!(
        newly_unknown_target_keys("r4-unknown-keys", "podman", table),
        ["extra_run_args"]
    );
    assert!(
        newly_unknown_target_keys("r4-unknown-keys", "podman", table).is_empty(),
        "each unknown key is reported once"
    );
    let bare = serde_json::json!({"kind": "bare", "machine": "box", "permissions": "guardian"});
    assert!(newly_unknown_target_keys("r4-bare", "bare", bare.as_object().unwrap()).is_empty());

    // The list of known keys is every setting a container table can carry.
    let every_setting = ContainerTemplate {
        gpus: Some("all".into()),
        shm_size: Some("1g".into()),
        memory_hard_limit: Some(true),
        image: "a:1".into(),
        pull_policy: ImagePullPolicy::Never,
        platform: Some("linux/amd64".into()),
        cpus: Some("2".into()),
        memory: Some("4g".into()),
        environment: BTreeMap::from([("A".into(), "1".into())]).into(),
        workspace_storage: PodmanWorkspaceStorage::ContainerLayer,
        build_cache: Some(TargetBuildCache {
            enabled: Some(true),
            directory: None,
            tools_directory: None,
            max_total_size: None,
            ..Default::default()
        }),
    };
    let serialized = serde_json::to_value(&every_setting).unwrap();
    let mut keys: Vec<_> = serialized.as_object().unwrap().keys().cloned().collect();
    let mut known: Vec<_> = targets::CONTAINER_TEMPLATE_KEYS.map(str::to_owned).to_vec();
    keys.sort();
    known.sort();
    assert_eq!(keys, known);
}

/// A machine whose file never named a workspace directory keeps using the
/// directory its workspaces are already in, under the former product name;
/// new machines get Mjolnir's own. Launch campaign finding C-17.
#[test]
fn a_machine_without_a_workspace_directory_keeps_the_existing_one() {
    let config: Config = toml::from_str(&format!(
        "version = {CONFIG_VERSION}\n[machines.box]\nkind = \"ssh\"\nhost = \"box\"\n"
    ))
    .unwrap();
    let Some(Machine::Ssh {
        workspace_prefix, ..
    }) = config.machines.get("box")
    else {
        panic!("an SSH machine");
    };
    assert_eq!(workspace_prefix, Path::new(LEGACY_WORKSPACE_PREFIX));
    assert_eq!(LEGACY_WORKSPACE_PREFIX, ".local/share/hel/workspaces");
    assert_eq!(DEFAULT_WORKSPACE_PREFIX, ".local/share/mjolnir/workspaces");
}

fn zai_profile(home: &Path, environment: BTreeMap<String, String>) -> HarnessProfile {
    fs::write(
        home.join("config.toml"),
        "model = \"glm-5.3\"\n\
         model_provider = \"zai\"\n\
         [model_providers.zai]\n\
         base_url = \"https://api.z.ai/api/v1\"\n\
         env_key = \"ZAI_API_KEY\"\n\
         wire_api = \"responses\"\n",
    )
    .expect("write Codex configuration");
    HarnessProfile {
        third_party_models: true,
        enabled: true,
        kind: HarnessKind::Codex,
        home: home.to_path_buf(),
        environment: environment.into(),
        context_window_bytes: None,
        models: Default::default(),
        legacy_subagents: Default::default(),
        guardian_review_model: None,
        legacy_muse_auto_review: None,
        load_balancing_may_consume_credits: false,
        claude_permission_mode: None,
        mjolnir_guardian: true,
        aws: None,
        codex_profile: None,
    }
}

/// #1160: a Codex profile that signs in with ChatGPT must never be able to use
/// an API key. It loses every variable Codex would take a credential or an
/// address from; a profile that uses an API key keeps them.
// Hard-won: c4e2838d: a leaked API key broke ChatGPT Codex turns
#[test]
fn codex_launch_protects_chatgpt_logins_and_allows_keys_for_fresh_profiles() {
    let environment = || {
        BTreeMap::from([
            ("OPENAI_API_KEY".to_owned(), "sk-svcacct-test".to_owned()),
            ("CODEX_API_KEY".to_owned(), "sk-test".to_owned()),
            ("CODEX_ACCESS_TOKEN".to_owned(), "token".to_owned()),
            (
                "OPENAI_BASE_URL".to_owned(),
                "https://example.invalid/v1".to_owned(),
            ),
            ("RUST_LOG".to_owned(), "info".to_owned()),
        ])
    };
    let profile = |kind: HarnessKind, home: &Path| HarnessProfile {
        enabled: true,
        environment: Default::default(),
        context_window_bytes: None,
        models: Default::default(),
        legacy_subagents: Default::default(),
        guardian_review_model: None,
        legacy_muse_auto_review: None,
        load_balancing_may_consume_credits: false,
        claude_permission_mode: None,
        mjolnir_guardian: true,
        aws: None,
        codex_profile: None,
        ..HarnessProfile::new(kind, home.to_path_buf())
    };
    let every_name = CODEX_CREDENTIAL_ENVIRONMENT.map(str::to_owned).to_vec();

    // A ChatGPT login, as `codex login` writes it.
    let chatgpt = tempfile::tempdir().expect("temporary home");
    fs::write(
        chatgpt.path().join("auth.json"),
        r#"{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"access_token":"a"}}"#,
    )
    .expect("write login");
    let chatgpt = profile(HarnessKind::Codex, chatgpt.path());
    assert_eq!(chatgpt.codex_login(), Some(CodexLogin::ChatGpt));
    let mut launched = environment();
    assert_eq!(
        chatgpt.exclude_harness_environment(&mut launched),
        every_name
    );
    assert_eq!(launched.keys().collect::<Vec<_>>(), ["RUST_LOG"]);

    // A profile without a login file can receive keys from the target.
    let home = tempfile::tempdir().expect("temporary home");
    let fresh = profile(HarnessKind::Codex, home.path());
    assert_eq!(fresh.codex_login(), None);
    let mut launched = environment();
    assert!(fresh.exclude_harness_environment(&mut launched).is_empty());
    assert_eq!(launched, environment());

    // `codex login --with-api-key` stores the key and says so.
    let api_key = tempfile::tempdir().expect("temporary home");
    fs::write(
        api_key.path().join("auth.json"),
        r#"{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test"}"#,
    )
    .expect("write login");
    let api_key = profile(HarnessKind::Codex, api_key.path());
    assert_eq!(api_key.codex_login(), Some(CodexLogin::ApiKey));
    let mut launched = environment();
    assert!(
        api_key
            .exclude_harness_environment(&mut launched)
            .is_empty()
    );
    assert_eq!(launched, environment());

    // A custom provider authenticates however its configuration says.
    let provider = tempfile::tempdir().expect("temporary home");
    let provider = zai_profile(provider.path(), BTreeMap::new());
    assert_eq!(provider.codex_login(), None);
    let mut launched = environment();
    assert!(
        provider
            .exclude_harness_environment(&mut launched)
            .is_empty()
    );
    assert_eq!(launched, environment());

    // Other harnesses do not read these variables for their own login.
    let claude = tempfile::tempdir().expect("temporary home");
    let claude = profile(HarnessKind::Claude, claude.path());
    assert_eq!(claude.codex_login(), None);
    let mut launched = environment();
    assert!(claude.exclude_harness_environment(&mut launched).is_empty());
    assert_eq!(launched, environment());
}

#[test]
fn an_api_key_codex_profile_needs_its_key_in_the_profile_environment() {
    let home = tempfile::tempdir().expect("temporary home");
    let without_key = zai_profile(home.path(), BTreeMap::new());
    without_key
        .validate("glm")
        .expect("the key lives outside Mjolnir's file, so the configuration is valid");
    let error = without_key
        .ensure_ready("glm")
        .expect_err("a missing key leaves the profile unusable")
        .to_string();
    assert!(error.contains("ZAI_API_KEY = { from_secret"), "{error}");
    assert!(error.contains("[profiles.glm.environment]"), "{error}");

    let with_key = zai_profile(
        home.path(),
        [("ZAI_API_KEY".to_owned(), "secret".to_owned())]
            .into_iter()
            .collect(),
    );
    with_key
        .validate("glm")
        .expect("a configured key validates");
    with_key
        .ensure_ready("glm")
        .expect("a configured key is ready");
    assert_eq!(
        with_key.auth_scheme(),
        AuthScheme::ApiKey {
            env_key: "ZAI_API_KEY".to_owned()
        }
    );
    assert_eq!(with_key.codex_provider_api_key().as_deref(), Some("secret"));
    assert_eq!(
        with_key.authentication_marker(),
        home.path().join("config.toml"),
        "the Codex configuration proves an API-key profile is set up"
    );
    assert_eq!(with_key.credential_freshness(b"{}"), None);
    assert_eq!(with_key.credential_expiry(b"{}"), None);
}

#[test]
fn a_bedrock_codex_profile_uses_the_aws_chain_without_an_api_key_or_login_file() {
    let home = tempfile::tempdir().expect("temporary home");
    fs::write(
        home.path().join("config.toml"),
        "model = \"global.openai.gpt-6-luna\"\n\
         model_provider = \"amazon-bedrock-runtime\"\n\
         [model_providers.amazon-bedrock-runtime.aws]\n\
         region = \"us-east-1\"\n",
    )
    .expect("write Codex configuration");
    let profile = HarnessProfile {
        environment: BTreeMap::new().into(),
        ..HarnessProfile::new(HarnessKind::Codex, home.path().to_path_buf())
    };

    profile
        .ensure_ready("bedrock")
        .expect("the AWS chain does not need a profile API key");
    assert_eq!(profile.auth_scheme(), AuthScheme::AwsCredentialChain);
    assert!(!profile.auth_scheme().uses_native_login_file());
    assert_eq!(
        profile.authentication_marker(),
        home.path().join("config.toml")
    );
    assert_eq!(profile.credential_freshness(b"{}"), None);
    assert_eq!(profile.credential_expiry(b"{}"), None);
    assert!(
        crate::credentials::login_command(&profile).is_err(),
        "an AWS role profile has no interactive Codex login"
    );
}

#[test]
fn an_inline_token_codex_profile_is_authenticated_without_a_login_file() {
    let home = tempfile::tempdir().expect("temporary home");
    // An inline-token provider never writes `auth.json`, so the profile is
    // proven by the same `config.toml` that carries the key.
    fs::write(
        home.path().join("config.toml"),
        "model = \"deepseek-flash\"\n\
         model_provider = \"deepseek\"\n\
         \n\
         [model_providers.deepseek]\n\
         base_url = \"https://api.deepseek.com/v1\"\n\
         experimental_bearer_token = \"inline-deepseek-key\"\n\
         wire_api = \"responses\"\n",
    )
    .expect("write Codex configuration");
    let profile = HarnessProfile {
        environment: BTreeMap::new().into(),
        ..HarnessProfile::new(HarnessKind::Codex, home.path().to_path_buf())
    };

    profile
        .validate("deepseek")
        .expect("an inline-token profile is valid");
    profile
        .ensure_ready("deepseek")
        .expect("an inline token needs no profile environment");
    assert_eq!(profile.auth_scheme(), AuthScheme::InlineApiKey);
    assert!(profile.auth_scheme().is_api_key());
    assert!(!profile.auth_scheme().uses_native_login_file());
    assert_eq!(
        profile.authentication_marker(),
        home.path().join("config.toml"),
        "the Codex configuration proves an inline-key profile is set up"
    );
    assert_eq!(profile.credential_freshness(b"{}"), None);
    assert_eq!(profile.credential_expiry(b"{}"), None);
    assert_eq!(
        profile.codex_provider_api_key().as_deref(),
        Some("inline-deepseek-key")
    );
    let error = crate::credentials::login_command(&profile)
        .expect_err("an inline-token profile has no interactive login")
        .to_string();
    assert!(error.contains("inlines its provider API key"), "{error}");
}

/// A Codex home that names its key variable works the way standalone Codex
/// does: an exported key reaches the profile without an `environment` entry,
/// and is never written to config.toml.
// Hard-won: d7a1bb61: an exported provider key worked standalone but failed under Mjolnir
#[test]
fn a_codex_profile_inherits_its_provider_key_from_the_environment_mjolnir_runs_in() {
    let home = tempfile::tempdir().expect("temporary home");
    zai_profile(home.path(), BTreeMap::new());
    let text = format!(
        "version = {CONFIG_VERSION}\n\n[profiles.glm]\nkind = \"codex\"\nhome = {:?}\n",
        home.path().to_string_lossy()
    );
    let read = |process: &[(&str, &str)]| -> Config {
        let process = process
            .iter()
            .map(|(name, value)| ((*name).to_owned(), (*value).to_owned()))
            .collect();
        with_secret_resolver(SecretResolver::fixed(process, BTreeMap::new()), || {
            toml::from_str(&text)
        })
        .expect("read the configuration")
    };

    let exported = read(&[("ZAI_API_KEY", "from-the-shell")]);
    let profile = &exported.profiles["glm"];
    assert_eq!(profile.environment["ZAI_API_KEY"], "from-the-shell");
    profile
        .ensure_ready("glm")
        .expect("the exported key is enough");
    let written = toml::to_string(&exported).expect("serialize");
    assert!(!written.contains("ZAI_API_KEY"), "{written}");
    assert!(!written.contains("from-the-shell"), "{written}");

    // An entry the profile sets wins over the environment.
    let explicit = format!("{text}\n[profiles.glm.environment]\nZAI_API_KEY = \"configured\"\n");
    let configured: Config = with_secret_resolver(
        SecretResolver::fixed(
            [("ZAI_API_KEY".to_owned(), "from-the-shell".to_owned())].into(),
            BTreeMap::new(),
        ),
        || toml::from_str(&explicit),
    )
    .expect("read the configuration");
    assert_eq!(
        configured.profiles["glm"].environment["ZAI_API_KEY"],
        "configured"
    );

    // Unset everywhere: the configuration still reads, the profile says how
    // to supply the key.
    let unset = read(&[]);
    let error = unset.profiles["glm"]
        .ensure_ready("glm")
        .expect_err("no key anywhere")
        .to_string();
    assert!(error.contains("export ZAI_API_KEY"), "{error}");
    assert!(error.contains("from_secret"), "{error}");
}

/// A DSH profile authenticates with the key saved in DSH itself first, then
/// the exported key, then the DSH home's `.env`, then Mjolnir's own secret.
/// The store is read as DSH writes it: comments, grant records it does not
/// interpret, and a file it refuses when others can read it.
// Hard-won: b526c21ff: DSH sessions ignored the key saved in DSH and refused to start
#[test]
fn a_dsh_profile_takes_its_key_from_dsh_before_the_environment_and_secrets() {
    let home = tempfile::tempdir().expect("temporary DSH home");
    let credentials = home.path().join(".credentials.yaml");
    let dotenv = home.path().join(".env");
    let write_private = |path: &Path, text: &str| {
        fs::write(path, text).expect("write DSH file");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            fs::set_permissions(path, fs::Permissions::from_mode(0o600)).expect("chmod 600");
        }
    };
    // The layout from dsh-credentials-local's README, as the Models settings
    // write it.
    write_private(
        &credentials,
        "version: 1\n\n\
         refs:\n  \
           # saved from the Models page\n  \
           DEEPSEEK_API_KEY: sk-saved-in-dsh\n  \
           OPENAI_API_KEY: sk-other\n\n\
         records:\n  \
           llm-pi-ai/openai-codex:\n    \
             kind: grant\n    \
             payload:\n      \
               type: oauth\n      \
               access: eyJhbGciOi\n",
    );
    fs::write(
        &dotenv,
        "export DEEPSEEK_API_KEY=\"sk-from-dotenv\" # home\n",
    )
    .expect("write .env");
    let text = format!(
        "version = {CONFIG_VERSION}\n\n[profiles.dsh]\nkind = \"dsh\"\nhome = {:?}\n\n\
         [profiles.dsh.environment]\nDEEPSEEK_API_KEY = {{ from_secret = \"DEEPSEEK_API_KEY\" }}\n",
        home.path().to_string_lossy()
    );
    let read = |process: &[(&str, &str)]| -> Config {
        let process = process
            .iter()
            .map(|(name, value)| ((*name).to_owned(), (*value).to_owned()))
            .collect();
        let secrets = BTreeMap::from([(
            "DEEPSEEK_API_KEY".to_owned(),
            "sk-mjolnir-secret".to_owned(),
        )]);
        with_secret_resolver(SecretResolver::fixed(process, secrets), || {
            toml::from_str(&text)
        })
        .expect("read the configuration")
    };
    let key = |config: &Config| config.profiles["dsh"].environment["DEEPSEEK_API_KEY"].clone();
    let exported = [("DEEPSEEK_API_KEY", "sk-exported")];

    let saved = read(&exported);
    assert_eq!(key(&saved), "sk-saved-in-dsh");
    saved.profiles["dsh"].ensure_ready("dsh").expect("ready");
    let written = toml::to_string(&saved).expect("serialize");
    assert!(!written.contains("sk-saved-in-dsh"), "{written}");
    assert!(written.contains("from_secret"), "{written}");

    fs::remove_file(&credentials).expect("remove DSH's store");
    assert_eq!(key(&read(&exported)), "sk-exported");
    assert_eq!(key(&read(&[])), "sk-from-dotenv");
    fs::remove_file(&dotenv).expect("remove .env");
    assert_eq!(key(&read(&[])), "sk-mjolnir-secret");

    // A browser sign-in is no key dsh-acp can send; say so rather than
    // reporting the key as simply missing.
    write_private(
        &credentials,
        "version: 1\nrecords:\n  deepseek-account-platform/default:\n    kind: grant\n    payload:\n      version: 1\n      token: account-token\n      issuer: https://platform.deepseek.com\n",
    );
    let text_without_secret = text.replace(
        "\n[profiles.dsh.environment]\nDEEPSEEK_API_KEY = { from_secret = \"DEEPSEEK_API_KEY\" }\n",
        "",
    );
    let signed_in_config = |text: &str| -> Config {
        with_secret_resolver(
            SecretResolver::fixed(BTreeMap::new(), BTreeMap::new()),
            || toml::from_str(text),
        )
        .expect("read the configuration")
    };
    let signed_in = signed_in_config(&text_without_secret);
    let error = signed_in.profiles["dsh"]
        .ensure_ready("dsh")
        .expect_err("no API key")
        .to_string();
    assert!(error.contains("signed in to a DeepSeek account"), "{error}");
    assert!(!error.contains("account-token"), "{error}");

    // DSH refuses a store others can read, so its key is never used. A key
    // from another source still works, because the session sends only the
    // key; with none, the refusal says how to fix the file.
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        write_private(
            &credentials,
            "version: 1\nrefs:\n  DEEPSEEK_API_KEY: sk-saved-in-dsh\n",
        );
        fs::set_permissions(&credentials, fs::Permissions::from_mode(0o644)).expect("chmod 644");
        assert_eq!(key(&read(&exported)), "sk-exported");
        let error = signed_in_config(&text_without_secret).profiles["dsh"]
            .ensure_ready("dsh")
            .expect_err("readable by others")
            .to_string();
        assert!(error.contains("chmod 600"), "{error}");
        assert!(!error.contains("sk-saved-in-dsh"), "{error}");
    }
}

/// A profile the catalog kept since loading follows the key a person saves,
/// rotates or removes in DSH's home, and falls back to the profile's own entry
/// when the files no longer have one.
// Hard-won: #1801: a DSH key saved after the daemon loaded its configuration never reached a retried discovery
#[test]
fn a_kept_dsh_profile_follows_the_key_saved_in_dsh_after_loading() {
    let home = tempfile::tempdir().expect("temporary DSH home");
    let credentials = home.path().join(".credentials.yaml");
    let dotenv = home.path().join(".env");
    let write_private = |path: &Path, text: &str| {
        fs::write(path, text).expect("write DSH file");
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            fs::set_permissions(path, fs::Permissions::from_mode(0o600)).expect("chmod 600");
        }
    };
    let load = |environment: &str| -> HarnessProfile {
        let text = format!(
            "version = {CONFIG_VERSION}\n\n[profiles.dsh]\nkind = \"dsh\"\nhome = {:?}\n{environment}",
            home.path().to_string_lossy()
        );
        let config: Config = with_secret_resolver(
            SecretResolver::fixed(BTreeMap::new(), BTreeMap::new()),
            || toml::from_str(&text),
        )
        .expect("read the configuration");
        config.profiles["dsh"].clone()
    };
    let refreshed = |profile: &mut HarnessProfile| {
        with_secret_resolver(
            SecretResolver::fixed(BTreeMap::new(), BTreeMap::new()),
            || profile.refresh_dsh_credentials(),
        );
        profile.environment.get("DEEPSEEK_API_KEY").cloned()
    };

    // No key anywhere at load time; one saved afterwards is found.
    let mut profile = load("");
    profile.ensure_ready("dsh").expect_err("no key yet");
    write_private(
        &credentials,
        "version: 1\nrefs:\n  DEEPSEEK_API_KEY: sk-first\n",
    );
    assert_eq!(refreshed(&mut profile).as_deref(), Some("sk-first"));
    profile.ensure_ready("dsh").expect("the saved key");

    // A rotated key replaces it, and DSH's `.env` is next once the store is gone.
    write_private(
        &credentials,
        "version: 1\nrefs:\n  DEEPSEEK_API_KEY: sk-second\n",
    );
    assert_eq!(refreshed(&mut profile).as_deref(), Some("sk-second"));
    fs::remove_file(&credentials).expect("remove DSH's store");
    fs::write(&dotenv, "DEEPSEEK_API_KEY=sk-dotenv\n").expect("write .env");
    assert_eq!(refreshed(&mut profile).as_deref(), Some("sk-dotenv"));
    fs::remove_file(&dotenv).expect("remove .env");
    assert_eq!(refreshed(&mut profile), None);
    profile.ensure_ready("dsh").expect_err("the key is gone");

    // The profile's own entry is what remains when the files lose theirs.
    let mut profile = load("\n[profiles.dsh.environment]\nDEEPSEEK_API_KEY = \"sk-table\"\n");
    write_private(
        &credentials,
        "version: 1\nrefs:\n  DEEPSEEK_API_KEY: sk-file\n",
    );
    assert_eq!(refreshed(&mut profile).as_deref(), Some("sk-file"));
    fs::remove_file(&credentials).expect("remove DSH's store");
    assert_eq!(refreshed(&mut profile).as_deref(), Some("sk-table"));
}

/// dsh-acp aborts on a malformed SDK profile patch and only its stderr says
/// why; the profile is refused up front with the file, line and YAML error.
// Hard-won: #1801: an unquoted `model: @preset/...` crashed DSH discovery with no actionable error
#[test]
fn a_dsh_profile_with_an_invalid_sdk_patch_is_refused_naming_the_file() {
    let home = tempfile::tempdir().expect("temporary DSH home");
    let patch = home
        .path()
        .join(crate::harness_runtime::DSH_SDK_PROFILE_PATCH_PATH);
    fs::create_dir_all(patch.parent().unwrap()).expect("create the SDK profile directory");
    let text = format!(
        "version = {CONFIG_VERSION}\n\n[profiles.dsh]\nkind = \"dsh\"\nhome = {:?}\n\n\
         [profiles.dsh.environment]\nDEEPSEEK_API_KEY = \"sk-test\"\n",
        home.path().to_string_lossy()
    );
    let config: Config = with_secret_resolver(
        SecretResolver::fixed(BTreeMap::new(), BTreeMap::new()),
        || toml::from_str(&text),
    )
    .expect("read the configuration");
    let profile = &config.profiles["dsh"];
    profile.ensure_ready("dsh").expect("no patch is fine");

    fs::write(&patch, "plugins: []\nmodel: @preset/example\n").expect("write the patch");
    let error = profile.ensure_ready("dsh").expect_err("invalid YAML");
    assert!(
        crate::refusal::Refusal::of(&error)
            .is_some_and(|refusal| refusal.kind() == crate::refusal::RefusalKind::Precondition),
        "{error:#}"
    );
    let text = format!("{error:#}");
    assert!(text.contains(&patch.display().to_string()), "{text}");
    assert!(text.contains("not valid YAML at line 2, column"), "{text}");
    assert!(text.contains("fix the profile configuration"), "{text}");

    fs::write(&patch, "plugins: []\nmodel: \"@preset/example\"\n").expect("quote the model");
    profile.ensure_ready("dsh").expect("quoted model is valid");
}

/// OpenCode signs in to a provider from a key in its environment, with no
/// stored login. An OpenCode profile inherits exactly the variables OpenCode
/// reads: its catalog's provider keys, the `env` lists of providers in its
/// configuration, and `{env:NAME}` references, from JSONC as OpenCode parses
/// it. A malformed file contributes nothing, as OpenCode skips it.
// Hard-won: 1e1e6f92c: OpenCode sessions never received provider keys exported to Mjolnir
#[test]
fn an_opencode_profile_inherits_the_provider_keys_opencode_reads() {
    let home = tempfile::tempdir().expect("temporary home");
    fs::write(
        home.path().join("opencode.jsonc"),
        r#"{
  // A gateway the person runs; its key is a configured provider's `env`.
  "provider": {
    "gateway": {
      "env": ["GATEWAY_KEY"],
      "options": { "baseURL": "{env:GATEWAY_URL}" },
    },
  },
}
"#,
    )
    .expect("write opencode.jsonc");
    fs::write(
        home.path().join("opencode.json"),
        "{'provider': {'other': {'env': ['MALFORMED_KEY']}}}\n",
    )
    .expect("write opencode.json");
    let text = format!(
        "version = {CONFIG_VERSION}\n\n[profiles.opencode]\nkind = \"open-code\"\nhome = {:?}\n",
        home.path().to_string_lossy()
    );
    let read = |process: &[(&str, &str)]| -> Config {
        let process = process
            .iter()
            .map(|(name, value)| ((*name).to_owned(), (*value).to_owned()))
            .collect();
        with_secret_resolver(SecretResolver::fixed(process, BTreeMap::new()), || {
            toml::from_str(&text)
        })
        .expect("read the configuration")
    };

    let exported = read(&[
        ("DEEPSEEK_API_KEY", "deepseek-key"),
        ("OPENROUTER_API_KEY", ""),
        ("GATEWAY_KEY", "gateway-key"),
        ("GATEWAY_URL", "https://gateway.example"),
        ("MALFORMED_KEY", "never-read"),
        ("UNRELATED_SECRET", "not-opencodes"),
    ]);
    let profile = &exported.profiles["opencode"];
    let inherited: BTreeMap<_, _> = profile
        .environment
        .resolved()
        .iter()
        .map(|(name, value)| (name.as_str(), value.as_str()))
        .collect();
    // An empty variable is unset, for OpenCode as for `from_env`.
    assert_eq!(
        inherited,
        BTreeMap::from([
            ("DEEPSEEK_API_KEY", "deepseek-key"),
            ("GATEWAY_KEY", "gateway-key"),
            ("GATEWAY_URL", "https://gateway.example"),
        ])
    );
    // A substituted URL is not a login.
    assert_eq!(
        profile.opencode_environment_logins(),
        ["DEEPSEEK_API_KEY", "GATEWAY_KEY"]
    );
    let written = toml::to_string(&exported).expect("serialize");
    assert!(!written.contains("deepseek-key"), "{written}");
    assert!(!written.contains("DEEPSEEK_API_KEY"), "{written}");

    let unset = read(&[]);
    assert!(
        unset.profiles["opencode"]
            .opencode_environment_logins()
            .is_empty()
    );
    // Exporting a key changes which models OpenCode offers, so a catalogue
    // cached without it must not answer.
    assert_ne!(
        profile.capabilities_key("opencode"),
        unset.profiles["opencode"].capabilities_key("opencode")
    );
}

// Hard-won: ee59e575: users were told to delete their supported profile model catalog
#[test]
fn a_codex_profile_may_name_its_own_model_catalog() {
    let home = tempfile::tempdir().expect("temporary home");
    let mut profile = zai_profile(
        home.path(),
        [("ZAI_API_KEY".to_owned(), "secret".to_owned())]
            .into_iter()
            .collect(),
    );
    let body = fs::read_to_string(home.path().join("config.toml")).expect("read");
    fs::write(
        home.path().join("config.toml"),
        format!("model_catalog_json = \"mine.json\"\n{body}"),
    )
    .expect("write");
    profile.enabled = true;
    // Mjolnir stages its own catalog and replaces the key there, so a
    // profile-authored file is not a reason to refuse.
    profile
        .validate("glm")
        .expect("a profile-authored catalog validates");
    assert_eq!(
        profile
            .codex_provider()
            .expect("read the profile's provider")
            .expect("a custom provider")
            .model_catalog_json,
        Some(std::path::PathBuf::from("mine.json")),
        "the file the profile names is recorded, though Mjolnir stages its own"
    );
}

/// Saving edits the user's file in place: comments, blank lines, and the
/// order of sections and keys survive a save that changes one value.
/// Launch campaign finding C-21.
// Hard-won: 25a04304: saving config deleted comments and rewrote user layout
#[test]
fn saving_keeps_the_files_comments_and_order() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let original = format!(
        "# My Mjolnir settings\nversion = {CONFIG_VERSION}\n\n\
         # Quiet, please.\n[notify]\ntitle = false # no counts in the title\nbell = true\n\n\
         [advanced]\n# Clocks help me debug.\ndetailed_activity_clocks = true\n"
    );
    fs::write(&path, &original).unwrap();
    let mut config = Config::load_from(&path).unwrap();
    config.notify.bell = false;
    config.save_to(&path).unwrap();

    let saved = fs::read_to_string(&path).unwrap();
    assert_eq!(saved, original.replace("bell = true", "bell = false"));
    assert_eq!(config.advanced.auto_afk_minutes, 0);
    assert!(!saved.contains("auto_afk_minutes"));
    assert_eq!(Config::load_from(&path).unwrap(), config);

    config.advanced.auto_afk_minutes = u32::MAX;
    config.save_to(&path).unwrap();
    assert!(
        fs::read_to_string(&path)
            .unwrap()
            .contains("auto_afk_minutes = 4294967295")
    );
    assert_eq!(
        Config::load_from(&path).unwrap().advanced.auto_afk_minutes,
        u32::MAX
    );

    // A version 12 file is marked as this build's, in place.
    fs::write(&path, "# keep me\nversion = 12 # the file format\n").unwrap();
    Config::load_from(&path).unwrap().save_to(&path).unwrap();
    assert_eq!(
        fs::read_to_string(&path).unwrap(),
        format!("# keep me\nversion = {CONFIG_VERSION} # the file format\n")
    );
}

/// A reference under `environment` resolves from `secrets.toml` beside the
/// configuration, and a save writes the reference back, never the value.
#[test]
fn environment_references_resolve_from_the_secrets_file_and_survive_a_save() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let secrets = directory.path().join(SECRETS_FILE);
    fs::write(&secrets, "PROVIDER_API_KEY = \"stored-value\"\n").unwrap();
    let original = format!(
        "version = {CONFIG_VERSION}\n\n[notify]\ntitle = false\nbell = true\n\n\
         [profiles.codex]\nkind = \"codex\"\nhome = \"/home/me/.codex\"\n\n\
         [profiles.codex.environment]\nPROVIDER_API_KEY = {{ from_secret = \"PROVIDER_API_KEY\" }}\n\
         PLAIN = \"value\"\n"
    );
    fs::write(&path, &original).unwrap();
    let mut config = Config::load_from(&path).unwrap();
    let environment = &config.profiles["codex"].environment;
    assert_eq!(environment["PROVIDER_API_KEY"], "stored-value");
    assert_eq!(environment["PLAIN"], "value");
    assert_eq!(
        environment.sources()["PROVIDER_API_KEY"],
        EnvironmentValue::FromSecret("PROVIDER_API_KEY".into())
    );

    config.notify.bell = false;
    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(!saved.contains("stored-value"), "{saved}");
    assert_eq!(saved, original.replace("bell = true", "bell = false"));
    assert_eq!(Config::load_from(&path).unwrap(), config);

    // A missing secret makes the profile unusable, not the configuration
    // unreadable, and an unrelated save still writes the reference back.
    fs::write(&secrets, "").unwrap();
    let mut config = Config::load_from(&path).unwrap();
    assert_eq!(
        config.profiles["codex"].environment.get("PROVIDER_API_KEY"),
        None
    );
    config.notify.bell = true;
    config.save_to(&path).unwrap();
    assert_eq!(fs::read_to_string(&path).unwrap(), original);
}

/// Test-and-fix C-8 reported a missing secret as a TOML parse error with a
/// caret hundreds of columns wide. Now the configuration loads, and the
/// profile names the entry and the file in one line where it is used.
// Hard-won: 871a4d9b: one unresolved profile secret prevented daemon startup
#[test]
fn a_missing_secret_is_named_in_one_line_where_its_profile_is_used() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let padding = "X".repeat(400);
    fs::write(
        &path,
        format!(
            "version = {CONFIG_VERSION}\n\n[profiles.codex]\nkind = \"codex\"\nhome = \"/home/me/.codex\"\n\n\
             [profiles.codex.environment]\nFAKE_TOKEN = {{ from_secret = \"FAKE_TOKEN\" }}\nPAD = \"{padding}\"\n"
        ),
    )
    .unwrap();
    let config = Config::load_from(&path).unwrap();
    let error = config.profiles["codex"].ensure_ready("codex").unwrap_err();
    // The person's to fix, so a client is told the reason, not "internal error".
    let refusal = crate::refusal::Refusal::of(&error).expect("the failure is a refusal");
    assert_eq!(refusal.kind(), crate::refusal::RefusalKind::Precondition);
    let error = format!("{error:#}");
    assert!(
        error
            .starts_with("profile \"codex\": FAKE_TOKEN = { from_secret = \"FAKE_TOKEN\" } needs "),
        "{error}"
    );
    assert!(error.contains(SECRETS_FILE), "{error}");
    assert!(!error.contains('\n'), "{error}");
}

// Hard-won: ee847f7: a save removed every top-level setting the user wrote
// out at its default, taking an explicit `[daemon] runtime = "host"` with it;
// retired keys nested in such a table were only removed by that accident.
#[test]
fn a_save_keeps_settings_written_at_their_default_and_removes_retired_keys() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let kept = format!(
        "version = {CONFIG_VERSION}\ntheme = \"auto\"\n\n[daemon]\nruntime = \"host\"\n\n[phone]\nenabled = false\n"
    );
    fs::write(
        &path,
        format!(
            "{kept}\n[subagents]\nmax_concurrent = 6\nenabled = true\n\n[quota]\nprefer = [\"codex\"]\n\n[sessionwiki]\nenabled = true\n"
        ),
    )
    .unwrap();
    Config::load_from(&path).unwrap().save_to(&path).unwrap();
    // The written default stays beside the removed key; a table that held
    // only a retired key goes with it.
    assert_eq!(
        fs::read_to_string(&path).unwrap(),
        format!("{kept}\n[subagents]\nmax_concurrent = 6\n")
    );
}

#[test]
fn obsolete_startup_settings_are_ignored_and_removed_when_saving() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let expected = sample_config();
    let original = toml::to_string(&expected).unwrap();
    for enabled in [true, false] {
        fs::write(&path, format!("{original}\n[startup]\nenabled = {enabled}\nprompt = false\nprofile = \"missing\"\ntarget = \"missing\"\n")).unwrap();
        let loaded = Config::load_from(&path).unwrap();
        assert_eq!(loaded, expected);
        assert!(
            serde_json::to_value(&loaded)
                .unwrap()
                .get("startup")
                .is_none()
        );
        loaded.save_to(&path).unwrap();
        assert!(!fs::read_to_string(&path).unwrap().contains("[startup]"));
    }
}

#[test]
fn retired_stopped_session_filters_load_and_are_dropped_on_save() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    for runtime in ["auto", "host", "podman", "docker"] {
        let legacy = format!(
            "version = 6\nshow_stopped_sessions = true\n\n[advanced]\nshow_stopped_sessions = true\n\n[quota]\nruntime = \"{runtime}\"\n"
        );
        fs::write(&path, &legacy).unwrap();
        let config = Config::load_from(&path).unwrap();
        assert_eq!(fs::read_to_string(&path).unwrap(), legacy);
        config.save_to(&path).unwrap();
        let body = fs::read_to_string(&path).unwrap();
        assert!(!body.contains("show_stopped_sessions"), "{body}");
        let saved: toml::Value = toml::from_str(&body).unwrap();
        assert!(
            saved
                .get("quota")
                .is_none_or(|quota| quota.get("runtime").is_none()),
            "{body}"
        );
        assert_eq!(Config::load_from(&path).unwrap(), config);
    }
}

#[test]
fn nested_home_mapping_keeps_config_credentials_and_session_data_together() {
    for (kind, credential) in [
        (HarnessKind::Muse, "auth.json"),
        (HarnessKind::MuseNative, "auth.json"),
        (
            HarnessKind::OpenCode,
            ".data/opencode/mjolnir-credentials.json",
        ),
    ] {
        let home = crate::target_path::join(
            Path::new("/private/session"),
            Path::new(kind.product_leaf()),
        );
        let mut environment = BTreeMap::from([("XDG_DATA_HOME".into(), "/unrelated".into())]);
        kind.configure_home_environment(&home, &mut environment);
        assert_eq!(environment["XDG_CONFIG_HOME"], "/private/session");
        assert_eq!(
            environment["XDG_DATA_HOME"],
            format!("/private/session/{}/.data", kind.product_leaf())
        );
        assert_eq!(
            kind.home_from_environment(&environment["XDG_CONFIG_HOME"]),
            home
        );
        assert_eq!(
            harness_authentication_marker(kind, &home),
            home.join(credential),
            "{kind:?}"
        );
    }
}

#[test]
fn native_muse_shares_muse_code_home_auth_and_sessions() {
    let home = Path::new("/private/instance/profiles/work/muse");
    assert_eq!(HarnessKind::MuseNative.product_leaf(), "muse");
    assert_eq!(HarnessKind::MuseNative.default_home_leaf(), ".config/muse");
    assert_eq!(
        HarnessKind::MuseNative.managed_profile_home_in(Path::new("/config"), "work"),
        Path::new("/config/profiles/work/muse")
    );
    assert_eq!(
        HarnessKind::MuseNative.nested_data_dir(home),
        Some(home.join(".data/muse"))
    );
    assert_eq!(
        HarnessKind::MuseNative.native_session_dirs(),
        [".data/muse/sessions"]
    );
    assert_eq!(
        HarnessKind::MuseNative.bridge_args(ExecutionPolicy::ConfiguredApprovals),
        ["acp", "--trust-workspace"]
    );
    assert_eq!(
        HarnessKind::MuseNative.bridge_args(ExecutionPolicy::Unconstrained),
        ["acp", "--trust-workspace", "--disable-sandbox"]
    );
    assert!(
        HarnessKind::MuseNative
            .execution_enforcement(ExecutionPolicy::ConfiguredApprovals)
            .is_none(),
        "configured approvals preserve Muse's own mode and approval judge"
    );
    let isolated = HarnessKind::MuseNative
        .execution_enforcement(ExecutionPolicy::Unconstrained)
        .expect("isolated targets select Muse's allowAll mode");
    assert_eq!(isolated.acp_mode(), Some("allowAll"));
    assert_eq!(isolated.launch_flag(), Some("--disable-sandbox"));
    assert_eq!(isolated.label(), "allowAll / sandbox-off");
    assert!(!HarnessKind::MuseNative.discovered_by_setup());
    assert!(HarnessKind::Muse.discovered_by_setup());
}

#[test]
fn native_muse_profile_home_ends_in_muses_xdg_leaf() {
    let mut config = Config::default();
    config.profiles.insert(
        "work".into(),
        HarnessProfile::new(HarnessKind::MuseNative, "/profiles/work/muse"),
    );
    config
        .validate()
        .expect("the XDG leaf is muse, not the kind id");
    config.profiles.get_mut("work").unwrap().home = PathBuf::from("/profiles/work/muse-native");
    let error = config.validate().unwrap_err().to_string();
    assert!(error.contains("must end in /muse"), "{error}");
}

fn sample_config() -> Config {
    Config {
        guardian: GuardianConfig::default(),
        images: ImagesConfig::default(),
        mcp: McpConfig::default(),
        version: CONFIG_VERSION,
        keys: Default::default(),
        sessions_side: Default::default(),
        sidebar_size: Default::default(),
        advanced: Default::default(),
        notify: Default::default(),
        spinner: SpinnerStyle::default(),
        theme: Default::default(),
        phone: PhoneConfig::default(),
        daemon: Default::default(),
        github: GithubConfig::default(),
        review: ReviewConfig::default(),
        sessionwiki: SessionWikiConfig::default(),
        subagents: SubagentConfig::default(),
        jev: Default::default(),
        quota: Default::default(),
        legacy_startup: (),
        default_targets: Default::default(),
        disabled_targets: Default::default(),
        machines: BTreeMap::new(),
        profiles: BTreeMap::from([(
            "codex-1".into(),
            HarnessProfile {
                environment: BTreeMap::from([("RUST_LOG".into(), "info".into())]).into(),
                ..HarnessProfile::new(HarnessKind::Codex, PathBuf::from("/home/test/.codex-one"))
            },
        )]),
        bundles: BTreeMap::from([(
            "hel".into(),
            ProjectBundle {
                primary_repo: "app".into(),
                repositories: vec![ProjectRepository {
                    id: "app".into(),
                    github: Some("BrokkAi/hel".into()),
                    local: None,
                    destination: PathBuf::from("app"),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
        )]),
        targets: BTreeMap::from([(
            "podman-default".into(),
            TargetTemplate::LocalPodman {
                container: ContainerTemplate {
                    gpus: None,
                    shm_size: None,
                    memory_hard_limit: None,
                    build_cache: None,
                    image: "ubuntu:24.04".into(),
                    pull_policy: ImagePullPolicy::Auto,
                    platform: None,
                    cpus: None,
                    memory: None,
                    environment: Default::default(),
                    workspace_storage: Default::default(),
                },
            },
        )]),
    }
}

/// A session or probe runs from a home Mjolnir staged for it, so every harness
/// is pointed at that home, macOS included.
#[test]
fn every_harness_is_pointed_at_its_staged_home() {
    for kind in HarnessKind::ALL {
        let mut environment = BTreeMap::new();
        let home = Path::new("/private/session").join(kind.product_leaf());
        kind.configure_staged_home_environment(&home, &mut environment);
        assert!(environment.contains_key(kind.home_env()), "{kind:?}");
        assert_eq!(
            kind.home_from_environment(&environment[kind.home_env()]),
            home,
            "{kind:?}"
        );
        if kind == HarnessKind::Kimi {
            assert_eq!(environment["KIMI_CODE_SESSION_LOCK"], "0");
        }
    }
}

/// Commands that act on the person's own profile home leave Claude's variable
/// unset on macOS, where the login lives in the Keychain, and set it
/// everywhere else.
#[test]
fn only_claude_on_macos_keeps_its_own_home_for_profile_commands() {
    let home = Path::new("/home/me/.claude-work");

    let mut mac = BTreeMap::new();
    HarnessKind::Claude.configure_profile_home_environment(home, HarnessHost::MacOs, &mut mac);
    assert!(mac.is_empty(), "{mac:?}");

    let mut linux = BTreeMap::new();
    HarnessKind::Claude.configure_profile_home_environment(home, HarnessHost::Other, &mut linux);
    assert_eq!(linux["CLAUDE_CONFIG_DIR"], home.to_string_lossy());

    for kind in HarnessKind::ALL {
        let mut environment =
            BTreeMap::from([("OPENCODE_CONFIG_DIR".into(), "/host/provider-config".into())]);
        kind.configure_profile_home_environment(
            Path::new("/home/me/muse"),
            HarnessHost::MacOs,
            &mut environment,
        );
        assert_eq!(environment["OPENCODE_CONFIG_DIR"], "/host/provider-config");
        assert_eq!(
            environment.contains_key(kind.home_env()),
            kind != HarnessKind::Claude,
            "{kind:?}"
        );
    }
}

#[test]
fn harness_mapping_and_permission_modes_are_fixed() {
    assert_eq!(HarnessKind::Codex.home_env(), "CODEX_HOME");
    assert_eq!(HarnessKind::Claude.home_env(), "CLAUDE_CONFIG_DIR");
    assert_eq!(HarnessKind::Kimi.home_env(), "KIMI_CODE_HOME");
    assert_eq!(HarnessKind::Grok.home_env(), "GROK_HOME");
    let codex = HarnessKind::Codex
        .execution_enforcement(ExecutionPolicy::Unconstrained)
        .unwrap();
    assert_eq!(codex.acp_mode(), Some("agent-full-access"));
    assert_eq!(codex.label(), "agent-full-access");
    let claude = HarnessKind::Claude
        .execution_enforcement(ExecutionPolicy::Unconstrained)
        .unwrap();
    assert_eq!(claude.acp_mode(), Some("bypassPermissions"));
    let kimi = HarnessKind::Kimi
        .execution_enforcement(ExecutionPolicy::Unconstrained)
        .unwrap();
    assert_eq!(kimi.acp_mode(), Some("auto"));
}

#[test]
fn unconstrained_enforcement_splits_acp_modes_from_launch_controls() {
    for kind in [HarnessKind::Codex, HarnessKind::Kimi] {
        let enforcement = kind
            .execution_enforcement(ExecutionPolicy::Unconstrained)
            .unwrap();
        assert_eq!(enforcement.acp_mode(), Some(enforcement.label()));
        assert_eq!(enforcement.launch_flag(), None);
    }
    assert_eq!(
        HarnessKind::Codex
            .execution_enforcement(ExecutionPolicy::Unconstrained)
            .unwrap()
            .launch_environment(),
        Some(("INITIAL_AGENT_MODE", "agent-full-access"))
    );
    let grok = HarnessKind::Grok
        .execution_enforcement(ExecutionPolicy::Unconstrained)
        .unwrap();
    assert_eq!(grok.acp_mode(), None);
    assert_eq!(grok.launch_flag(), Some("--always-approve"));
    assert_eq!(grok.label(), "always-approve / sandbox-off");
    assert_eq!(grok.launch_environment(), Some(("GROK_SANDBOX", "off")));
    let claude = HarnessKind::Claude
        .execution_enforcement(ExecutionPolicy::Unconstrained)
        .unwrap();
    assert_eq!(claude.acp_mode(), Some("bypassPermissions"));
    assert_eq!(claude.label(), "bypassPermissions / sandbox-off");
    let muse = HarnessKind::Muse
        .execution_enforcement(ExecutionPolicy::Unconstrained)
        .unwrap();
    // allowAll emits no permission requests, so the adapter's client-side
    // auto-review would have nothing to decide: isolated targets run Muse
    // without permission checks, like OpenCode's `permission = "allow"`.
    assert_eq!(muse.acp_mode(), Some("allowAll"));
    assert_eq!(muse.label(), "allowAll / no-review / sandbox-off / :ask-me");
    assert_eq!(muse.acp_setting(), Some(("auto_review", "off")));
    assert_eq!(
        muse.launch_environment(),
        Some(("MUSE_APPROVAL_MODE", "allowAll"))
    );
    assert_eq!(
        muse.launch_argument(),
        Some(LaunchArgument {
            variable: "MUSE_SERVE_ARGS",
            word: "--disable-sandbox",
            present: true,
        })
    );
    assert_eq!(
        muse.staged_setting().map(|setting| setting.value),
        Some(":ask-me")
    );
}

#[test]
fn configured_approvals_preserve_other_profiles_and_select_guardians() {
    for kind in HarnessKind::ALL {
        let mut stored = Config::default();
        stored.profiles.insert(
            "p".into(),
            HarnessProfile {
                mjolnir_guardian: false,
                ..HarnessProfile::new(kind, PathBuf::from("/profiles").join(kind.product_leaf()))
            },
        );
        let text = toml::to_string(&stored).expect("serialize the profile");
        let config: Config = toml::from_str(&text).expect("load a profile with guardian disabled");
        config
            .validate()
            .expect("all harnesses can disable Mjolnir review");
        let disabled = config.profiles["p"].approval_choices();
        let enabled = ApprovalChoices {
            mjolnir_guardian: true,
            ..disabled
        };
        assert!(kind.mjolnir_guardian_reviews(ExecutionPolicy::ConfiguredApprovals, enabled));
        assert!(!kind.mjolnir_guardian_reviews(ExecutionPolicy::ConfiguredApprovals, disabled));
        assert!(!kind.mjolnir_guardian_reviews(ExecutionPolicy::Unconstrained, enabled));
    }

    let mut config = Config::default();
    assert_eq!(config.guardian, GuardianConfig::default());
    let default_toml = toml::to_string(&config).expect("serialize default config");
    assert!(!default_toml.contains("[guardian]"));

    config.guardian = GuardianConfig {
        enabled: false,
        local_classifier: false,
        use_gpu: false,
        gpu_device: Some(2),
        container_permissions: PermissionMode::Guardian,
    };
    let custom_toml = toml::to_string(&config).expect("serialize custom guardian config");
    let loaded: Config = toml::from_str(&custom_toml).expect("round-trip [guardian] settings");
    assert_eq!(loaded.guardian, config.guardian);
    config.guardian.gpu_device = Some(i32::MAX as u32 + 1);
    assert!(config.validate().is_err());

    let profile_on = HarnessProfile::new(HarnessKind::Kimi, PathBuf::from("/profiles/kimi"));
    let profile_off = HarnessProfile {
        mjolnir_guardian: false,
        ..profile_on.clone()
    };
    let mut global_on = Config::default();
    assert!(
        global_on
            .profile_approval_choices(&profile_on)
            .mjolnir_guardian
    );
    assert!(
        !global_on
            .profile_approval_choices(&profile_off)
            .mjolnir_guardian
    );
    global_on.guardian.enabled = false;
    assert!(
        !global_on
            .profile_approval_choices(&profile_on)
            .mjolnir_guardian
    );
    assert!(
        !global_on
            .profile_approval_choices(&profile_off)
            .mjolnir_guardian
    );

    let codex = HarnessKind::Codex
        .execution_enforcement(ExecutionPolicy::ConfiguredApprovals)
        .expect("Codex ACP selects guardian explicitly");
    assert_eq!(codex.acp_mode(), Some("agent"));
    assert_eq!(
        codex.launch_environment(),
        Some(("INITIAL_AGENT_MODE", "agent"))
    );
    let claude = HarnessKind::Claude
        .execution_enforcement(ExecutionPolicy::ConfiguredApprovals)
        .expect("Claude selects its Auto mode as guardian");
    assert_eq!(claude.acp_mode(), Some("auto"));
    assert_eq!(claude.label(), "auto / guardian");
    assert_eq!(claude.session_sandbox(), None);
    assert_eq!(claude.staged_setting(), None);
    let muse = HarnessKind::Muse
        .execution_enforcement(ExecutionPolicy::ConfiguredApprovals)
        .expect("Muse selects promptUnmatched + auto-review as guardian");
    assert_eq!(muse.acp_mode(), Some("promptUnmatched"));
    assert_eq!(muse.acp_setting(), Some(("auto_review", "on")));
    assert_eq!(muse.label(), "promptUnmatched / auto-review / :ask-me");
    assert_eq!(
        muse.launch_environment(),
        Some(("MUSE_APPROVAL_MODE", "promptUnmatched"))
    );
    assert_eq!(
        muse.launch_argument(),
        Some(LaunchArgument {
            variable: "MUSE_SERVE_ARGS",
            word: "--disable-sandbox",
            present: false,
        })
    );
    assert_eq!(
        muse.staged_setting().map(|setting| setting.value),
        Some(":ask-me")
    );

    for kind in [HarnessKind::Kimi, HarnessKind::Grok] {
        assert_eq!(
            kind.execution_enforcement(ExecutionPolicy::ConfiguredApprovals),
            None,
            "{kind:?}"
        );
    }
}

/// A config file written while Muse profiles could opt back into review on
/// unconstrained targets (`muse_auto_review`, 2.60 to 2.71) still loads on any
/// profile kind. The key is ignored and dropped when the file is saved: Muse
/// follows its runtime's policy like every harness, running unconstrained
/// sessions without permission checks and guardian ones with auto-review.
#[test]
fn a_stored_muse_auto_review_still_loads_and_no_longer_changes_review() {
    for (kind, home) in [
        ("muse", "/home/test/.config/muse"),
        ("codex", "/home/test/.codex"),
    ] {
        let text = format!(
            "version = {CONFIG_VERSION}\n[profiles.p]\nkind = \"{kind}\"\n\
             home = \"{home}\"\nmuse_auto_review = true\n"
        );
        let config: Config = toml::from_str(&text).expect("read the stored profile");
        config.validate().expect("the legacy key is accepted");
        let saved = toml::to_string(&config).unwrap();
        assert!(!saved.contains("muse_auto_review"), "{saved}");
    }

    let text = format!(
        "version = {CONFIG_VERSION}\n[profiles.muse]\nkind = \"muse\"\n\
         home = \"/home/test/.config/muse\"\nmuse_auto_review = true\n"
    );
    let config: Config = toml::from_str(&text).unwrap();
    let muse = &config.profiles["muse"];
    let enforcement = muse
        .execution_enforcement(ExecutionPolicy::Unconstrained)
        .expect("Muse enforces an execution policy");
    assert_eq!(enforcement.acp_mode(), Some("allowAll"));
    assert_eq!(enforcement.acp_setting(), Some(("auto_review", "off")));
    let mut environment = BTreeMap::new();
    muse.configure_execution_environment(ExecutionPolicy::Unconstrained, &mut environment)
        .unwrap();
    assert_eq!(
        environment.get("MUSE_APPROVAL_MODE").map(String::as_str),
        Some("allowAll")
    );
    let guardian = muse
        .execution_enforcement(ExecutionPolicy::ConfiguredApprovals)
        .expect("Muse guardian enforces an execution policy");
    assert_eq!(guardian.acp_mode(), Some("promptUnmatched"));
    assert_eq!(guardian.acp_setting(), Some(("auto_review", "on")));
}

// Hard-won: #1278: guardian Muse kept a stale --disable-sandbox in MUSE_SERVE_ARGS
#[test]
fn muse_sandbox_word_converges_with_each_policy_and_keeps_user_flags() {
    let mut environment = BTreeMap::from([(
        "MUSE_SERVE_ARGS".to_owned(),
        "--trust-workspace  --disable-sandbox --log-level debug".to_owned(),
    )]);
    let serve_args =
        |environment: &BTreeMap<String, String>| environment.get("MUSE_SERVE_ARGS").cloned();

    HarnessKind::Muse
        .configure_execution_environment(ExecutionPolicy::ConfiguredApprovals, &mut environment)
        .unwrap();
    assert_eq!(
        serve_args(&environment).as_deref(),
        Some("--trust-workspace --log-level debug")
    );
    HarnessKind::Muse
        .configure_execution_environment(ExecutionPolicy::Unconstrained, &mut environment)
        .unwrap();
    assert_eq!(
        serve_args(&environment).as_deref(),
        Some("--trust-workspace --log-level debug --disable-sandbox")
    );
    HarnessKind::Muse
        .configure_execution_environment(ExecutionPolicy::ConfiguredApprovals, &mut environment)
        .unwrap();
    assert_eq!(
        serve_args(&environment).as_deref(),
        Some("--trust-workspace --log-level debug")
    );

    // A variable that held only the sandbox word is removed, not left empty.
    let mut environment = BTreeMap::new();
    HarnessKind::Muse
        .configure_execution_environment(ExecutionPolicy::Unconstrained, &mut environment)
        .unwrap();
    assert_eq!(
        serve_args(&environment).as_deref(),
        Some("--disable-sandbox")
    );
    HarnessKind::Muse
        .configure_execution_environment(ExecutionPolicy::ConfiguredApprovals, &mut environment)
        .unwrap();
    assert_eq!(serve_args(&environment), None);
}

#[test]
fn bridge_args_carry_the_acp_subcommand_per_harness() {
    for policy in [
        ExecutionPolicy::ConfiguredApprovals,
        ExecutionPolicy::Unconstrained,
    ] {
        assert!(HarnessKind::Codex.bridge_args(policy).is_empty());
        assert!(HarnessKind::Claude.bridge_args(policy).is_empty());
        assert_eq!(HarnessKind::Kimi.bridge_args(policy), ["acp"]);
        assert_eq!(
            HarnessKind::Grok.bridge_args(policy),
            if policy.is_unconstrained() {
                vec!["agent", "--always-approve", "stdio"]
            } else {
                vec!["agent", "stdio"]
            },
            "policy: {policy:?}"
        );
    }
}

#[test]
fn bundle_rejects_traversal_and_duplicate_destinations() {
    let mut config = sample_config();
    config.bundles.get_mut("hel").unwrap().repositories[0].destination = PathBuf::from("../escape");
    assert!(format!("{:#}", config.validate().unwrap_err()).contains("'..'"));

    let mut config = sample_config();
    let bundle = config.bundles.get_mut("hel").unwrap();
    bundle.repositories.push(ProjectRepository {
        id: "docs".into(),
        github: Some("BrokkAi/docs".into()),
        local: None,
        destination: PathBuf::from("app"),
        git_ref: None,
        mbx_namespace: None,
    });
    assert!(
        config
            .validate()
            .unwrap_err()
            .to_string()
            .contains("overlapping destinations")
    );
}

#[test]
fn bundle_requires_existing_primary_repository() {
    let mut config = sample_config();
    config.bundles.get_mut("hel").unwrap().primary_repo = "missing".into();
    assert!(
        config
            .validate()
            .unwrap_err()
            .to_string()
            .contains("does not exist")
    );
}

#[test]
fn bundle_config_round_trip_removes_http_userinfo_and_keeps_ssh_user() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let mut config = sample_config();
    let repository = &mut config.bundles.get_mut("hel").unwrap().repositories[0];
    repository.github = Some("https://gitlab.example/team/hel.git?token=route#checkout".into());
    let mut ssh = repository.clone();
    ssh.id = "ssh".into();
    ssh.destination = "ssh".into();
    ssh.github = Some("ssh://build@gitlab.example/team/hel.git".into());
    config
        .bundles
        .get_mut("hel")
        .unwrap()
        .repositories
        .push(ssh);
    config.save_to(&path).unwrap();

    // Loading keeps the old source usable, and an ordinary save must also
    // remove the credentials from the actual file when preserving comments.
    let body = fs::read_to_string(&path).unwrap().replace(
        "https://gitlab.example",
        "https://user:password@gitlab.example",
    );
    fs::write(&path, format!("# keep this comment\n{body}")).unwrap();
    let loaded = Config::load_from(&path).unwrap();
    assert_eq!(loaded.bundles, config.bundles);
    loaded.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(saved.starts_with("# keep this comment"));
    assert!(!saved.contains("user:password"));
    assert_eq!(Config::load_from(&path).unwrap().bundles, config.bundles);
}

#[test]
fn bundle_repository_sources_must_be_network_urls_or_github_shorthand() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    sample_config().save_to(&path).unwrap();
    let original_config = fs::read_to_string(&path).unwrap();

    for source in [
        "./repo",
        "~/repo",
        "owner@host/repo",
        "file:mirror/repo",
        "BrokkAi/hel+fork",
        "owner/repo?ref=main",
    ] {
        let mut config = sample_config();
        config.bundles.get_mut("hel").unwrap().repositories[0].github = Some(source.into());
        assert!(
            config.validate().is_err(),
            "Config::validate accepted {source:?}"
        );

        fs::write(&path, original_config.replace("BrokkAi/hel", source)).unwrap();
        assert!(
            Config::load_from(&path).is_err(),
            "Config::load_from accepted {source:?}"
        );
    }

    for source in [
        "git@github.com:owner/repo",
        "git@gitlab.example:o/r",
        "https://github.com/BrokkAi/hel",
        "BrokkAi/hel",
    ] {
        let mut config = sample_config();
        config.bundles.get_mut("hel").unwrap().repositories[0].github = Some(source.into());
        config.save_to(&path).unwrap();

        let loaded = Config::load_from(&path).unwrap_or_else(|error| panic!("{source}: {error:#}"));
        assert_eq!(loaded.bundles, config.bundles);
        loaded.save_to(&path).unwrap();
        assert_eq!(Config::load_from(&path).unwrap(), loaded);
    }
}

#[test]
fn bundle_accepts_one_absolute_local_source() {
    let mut config = sample_config();
    {
        let repository = &mut config.bundles.get_mut("hel").unwrap().repositories[0];
        repository.github = None;
        // A local source is a directory on this controller.
        repository.local = Some(std::env::temp_dir().join("app"));
    }
    config.validate().unwrap();

    config.bundles.get_mut("hel").unwrap().repositories[0].local =
        Some(PathBuf::from("relative/app"));
    assert!(
        config
            .validate()
            .unwrap_err()
            .to_string()
            .contains("absolute")
    );
}

#[test]
fn bundle_requires_exactly_one_repository_source() {
    let mut config = sample_config();
    config.bundles.get_mut("hel").unwrap().repositories[0].local =
        Some(PathBuf::from("/home/test/src/app"));
    assert!(
        config
            .validate()
            .unwrap_err()
            .to_string()
            .contains("exactly one")
    );
}

#[test]
fn config_toml_round_trip_is_atomic() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("nested/config.toml");
    let mut config = sample_config();
    config.sidebar_size = crate::workspace::PaneSize::Minimized;
    config.images.repository = Some("localhost:5000/projects".into());
    config
        .images
        .bundles
        .entry("hel".into())
        .or_default()
        .insert(
            "linux/amd64".into(),
            "localhost:5000/projects/hel:recipe".into(),
        );
    config.images.bundles.insert(
        "retired".into(),
        BTreeMap::from([(
            "linux/amd64".into(),
            "localhost:5000/projects/retired:recipe".into(),
        )]),
    );
    config.save_to(&path).unwrap();
    let loaded = Config::load_from(&path).unwrap();
    assert_eq!(
        loaded.session_image(Some("retired"), "podman-default", "linux/amd64"),
        Some("ubuntu:24.04")
    );
    assert!(loaded.images.bundles.contains_key("retired"));
    assert_eq!(
        loaded.session_image(Some("hel"), "podman-default", "linux/amd64"),
        Some("localhost:5000/projects/hel:recipe")
    );
    assert_eq!(
        loaded.session_image(Some("hel"), "podman-default", "linux/arm64"),
        Some("ubuntu:24.04")
    );
    assert_eq!(
        loaded.session_image(None, "podman-default", "linux/amd64"),
        Some("ubuntu:24.04")
    );
    assert_eq!(Config::load_from(&path).unwrap(), config);
    assert!(!fs::read_to_string(&path).unwrap().contains("pull_policy"));
    assert_eq!(
        fs::read_to_string(path)
            .unwrap()
            .matches("kind = \"podman\"")
            .count(),
        1
    );
    assert!(
        fs::read_dir(directory.path().join("nested"))
            .unwrap()
            .all(|entry| {
                !entry
                    .unwrap()
                    .file_name()
                    .to_string_lossy()
                    .ends_with(".tmp")
            })
    );
}

#[test]
fn github_app_configuration_is_optional_and_round_trips() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(&path, "version = 1\n").unwrap();
    let legacy = Config::load_from(&path).unwrap();
    assert_eq!(legacy.github, GithubConfig::default());
    assert!(legacy.github.watch.enabled);
    assert!(legacy.github_events_enabled());
    legacy.save_to(&path).unwrap();
    assert!(!fs::read_to_string(&path).unwrap().contains("[github"));

    let mut configured = Config::default();
    configured.github.app = Some(GithubAppConfig {
        app_id: 1234,
        private_key_path: PathBuf::from("/controller/keys/app.pem"),
        installations: BTreeMap::from([("Acme".into(), 5678)]),
        session_permissions: Some(BTreeMap::from([(
            "contents".into(),
            GithubPermissionLevel::Write,
        )])),
        token_permissions: Some(BTreeMap::from([(
            "statuses".into(),
            GithubPermissionLevel::Read,
        )])),
    });
    configured.github.session_token_path = Some(PathBuf::from("~/.secrets/gh_agents_pat"));
    configured.github.session_credentials = false;
    configured.github.watch.interval_seconds = 30;
    configured.github.watch.api_base = "http://127.0.0.1:9411".into();
    configured.github.watch.enabled = false;
    assert!(!configured.github_events_enabled());
    configured.save_to(&path).unwrap();
    let body = fs::read_to_string(&path).unwrap();
    assert!(body.contains("[github.app]"), "{body}");
    assert!(body.contains("session_credentials = false"), "{body}");
    assert!(body.contains("[github.app.installations]"), "{body}");
    assert!(body.contains("[github.app.session_permissions]"), "{body}");
    assert!(body.contains("[github.app.token_permissions]"), "{body}");
    assert!(body.contains("[github.watch]"), "{body}");
    assert!(!body.contains("[mailbox]"), "{body}");
    assert!(body.contains("[github.watch]\nenabled = false"), "{body}");
    let serialized: toml::Value = toml::from_str(&body).unwrap();
    assert_eq!(
        serialized["github"]["watch"]["enabled"].as_bool(),
        Some(false)
    );
    assert_eq!(Config::load_from(&path).unwrap(), configured);

    let mut jev_off = Config::default();
    jev_off.jev.enabled = false;
    assert!(jev_off.github_events_enabled());

    fs::write(
        &path,
        "version = 1\n[github.watch]\nlocal_inference = true\nuse_gpu = false\n",
    )
    .unwrap();
    let legacy = Config::load_from(&path).unwrap();
    legacy.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(!saved.contains("local_inference"));
    assert!(!saved.contains("use_gpu"));

    for (legacy, current, expected) in [
        (Some(false), None, false),
        (None, Some(false), false),
        (Some(false), Some(true), false),
        (Some(true), Some(false), false),
        (Some(true), Some(true), true),
    ] {
        // Automatic continuation was removed (#1532); its section still loads.
        let mut body = "version = 17\n[continuation]\nenabled = false\n".to_owned();
        if let Some(enabled) = legacy {
            body.push_str(&format!("[mailbox]\nenabled = {enabled}\n"));
        }
        if let Some(enabled) = current {
            body.push_str(&format!("[github.watch]\nenabled = {enabled}\n"));
        }
        fs::write(&path, body).unwrap();
        let loaded = Config::load_from(&path).unwrap();
        assert_eq!(loaded.github.watch.enabled, expected);
        loaded.save_to(&path).unwrap();
        let saved = fs::read_to_string(&path).unwrap();
        assert!(!saved.contains("[mailbox]"), "{saved}");
        assert!(!saved.contains("[continuation]"), "{saved}");
        assert_eq!(
            Config::load_from(&path).unwrap().github.watch.enabled,
            expected
        );
        if !expected {
            assert!(saved.contains("[github.watch]\nenabled = false"), "{saved}");
        }
    }

    fs::write(
        &path,
        "version = 14\n[github.app]\napp_id = 0\nprivate_key_path = 'app.pem'\n",
    )
    .unwrap();
    let error = format!("{:#}", Config::load_from(&path).unwrap_err());
    assert!(
        error.contains("app_id must be a positive integer"),
        "{error}"
    );
}

#[test]
fn save_review_reloads_latest_config_and_preserves_unrelated_sections() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let initial = sample_config();
    initial.save_to(&path).unwrap();

    // Simulate a concurrent dashboard changing an unrelated section after
    // the editor opened. The review save must start from this newer file.
    let mut latest = Config::load_from(&path).unwrap();
    latest.phone.enabled = false;
    latest.daemon.runtime = DaemonRuntime::Podman;
    latest.daemon.image = Some("example.test/daemon:fixture".into());
    latest.daemon.mounts = vec![PathBuf::from("/srv/review-projects")];
    latest
        .profiles
        .get_mut("codex-1")
        .unwrap()
        .environment
        .insert("LATEST_SETTING".into(), "kept".into());
    latest.save_to(&path).unwrap();
    let current = fs::read_to_string(&path).unwrap();
    let previous_version = format!("version = {CONFIG_VERSION}");
    assert!(current.contains(&previous_version));
    fs::write(
        &path,
        current.replacen(&previous_version, "version = 20", 1),
    )
    .unwrap();

    let review = ReviewConfig {
        legacy: None,
        disabled: false,
        reviewers: vec![
            SubagentChoice {
                model: "review-model".into(),
                effort: Some("high".into())
            };
            3
        ],
        brief_writer: Some(BriefWriterConfig {
            enabled: true,
            model: "brief-model".into(),
            effort: Some("high".into()),
        }),
    };
    let saved = Config::save_review_to(&path, review.clone()).unwrap();
    assert_eq!(saved.version, CONFIG_VERSION);
    assert_eq!(saved.review, review);
    assert_eq!(saved.review.reviewers.len(), 3);
    assert_eq!(saved.daemon, latest.daemon);
    assert!(!saved.phone.enabled);
    assert_eq!(
        saved.profiles["codex-1"].environment.get("LATEST_SETTING"),
        Some(&"kept".to_owned())
    );
    assert_eq!(Config::load_from(&path).unwrap(), saved);
}

#[test]
fn update_to_serializes_disjoint_process_edits() {
    const CHILD: &str = "HEL_CONFIG_UPDATE_CHILD";
    const PATH: &str = "HEL_CONFIG_UPDATE_PATH";
    const READY: &str = "HEL_CONFIG_UPDATE_READY";
    const SECOND_STARTED: &str = "HEL_CONFIG_UPDATE_SECOND_STARTED";
    const RELEASE: &str = "HEL_CONFIG_UPDATE_RELEASE";
    let Some(role) = std::env::var_os(CHILD) else {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("config.toml");
        sample_config().save_to(&path).unwrap();
        let ready = directory.path().join("ready");
        let second_started = directory.path().join("second-started");
        let release = directory.path().join("release");

        let executable = std::env::current_exe().unwrap();
        let mut first = std::process::Command::new(&executable)
            .args([
                "--exact",
                "config::tests::update_to_serializes_disjoint_process_edits",
                "--nocapture",
            ])
            .env(CHILD, "phone")
            .env(PATH, &path)
            .env(READY, &ready)
            .env(SECOND_STARTED, &second_started)
            .env(RELEASE, &release)
            .spawn()
            .unwrap();
        // The first child writes this only after it has acquired the
        // sibling lock and entered its edit closure.
        let first_entered = (0..1000).any(|_| {
            if ready.exists() {
                return true;
            }
            std::thread::sleep(std::time::Duration::from_millis(10));
            false
        }) || ready.exists();

        let mut second = std::process::Command::new(&executable)
            .args([
                "--exact",
                "config::tests::update_to_serializes_disjoint_process_edits",
                "--nocapture",
            ])
            .env(CHILD, "profile")
            .env(PATH, &path)
            .env(READY, &ready)
            .env(SECOND_STARTED, &second_started)
            .env(RELEASE, &release)
            .spawn()
            .unwrap();
        let second_reached_update = (0..1000).any(|_| {
            if second_started.exists() {
                return true;
            }
            std::thread::sleep(std::time::Duration::from_millis(10));
            false
        }) || second_started.exists();
        let second_blocked = second.try_wait().unwrap().is_none();
        // Always release the first child before asserting, so a failed
        // observation cannot leave a child waiting after this test exits.
        fs::write(&release, b"release").unwrap();
        let first_status = first.wait().unwrap();
        let second_status = second.wait().unwrap();
        assert!(first_entered, "first config update child never entered");
        assert!(
            second_reached_update,
            "second config update child never reached its update"
        );
        assert!(second_blocked, "second config update child was not blocked");
        assert!(
            first_status.success(),
            "first config update child failed: {first_status}"
        );
        assert!(
            second_status.success(),
            "second config update child failed: {second_status}"
        );

        let config = Config::load_from(&path).unwrap();
        assert!(!config.phone.enabled);
        assert_eq!(
            config.profiles["codex-1"].environment.get("CONCURRENT"),
            Some(&"kept".to_owned())
        );
        return;
    };

    let path = PathBuf::from(std::env::var_os(PATH).unwrap());
    let role = role.to_string_lossy();
    let ready = PathBuf::from(std::env::var_os(READY).unwrap());
    let second_started = PathBuf::from(std::env::var_os(SECOND_STARTED).unwrap());
    let release = PathBuf::from(std::env::var_os(RELEASE).unwrap());
    if role == "profile" {
        // Confirm the first process owns the stable lock before telling
        // the parent it can release it. This cannot pass merely because
        // the second process was slow to reach update_to.
        let lock = OpenOptions::new()
            .read(true)
            .write(true)
            .open(config_lock_path(&path))
            .unwrap();
        assert!(matches!(
            lock.try_lock(),
            Err(std::fs::TryLockError::WouldBlock)
        ));
        fs::write(&second_started, b"started").unwrap();
    }
    Config::update_to(&path, |config| {
        match role.as_ref() {
            "phone" => {
                fs::write(&ready, b"entered").unwrap();
                while !release.exists() {
                    std::thread::sleep(std::time::Duration::from_millis(10));
                }
                config.phone.enabled = false;
            }
            "profile" => {
                config
                    .profiles
                    .get_mut("codex-1")
                    .unwrap()
                    .environment
                    .insert("CONCURRENT".into(), "kept".into());
            }
            other => panic!("unknown config update child role {other:?}"),
        }
        Ok(())
    })
    .unwrap();
}

#[test]
fn cancellable_config_edit_can_leave_a_contended_lock_without_saving() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let guard = ConfigLock::acquire(&path).unwrap();
    let attempts = std::cell::Cell::new(0);
    let result = Config::update_to_cancellable(
        &path,
        &|| {
            attempts.set(attempts.get() + 1);
            attempts.get() > 1
        },
        |_| -> Result<()> { panic!("an edit cancelled while waiting must not start") },
    );
    assert!(format!("{:#}", result.unwrap_err()).contains("file lock wait cancelled"));
    assert!(!path.exists());
    drop(guard);

    let cancelled = std::cell::Cell::new(false);
    let result = Config::update_to_cancellable(&path, &|| cancelled.get(), |_| {
        cancelled.set(true);
        Ok(())
    });
    assert!(format!("{:#}", result.unwrap_err()).contains("configuration edit cancelled"));
    assert!(!path.exists());
}

#[test]
fn update_to_failure_leaves_the_previous_file_unchanged() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    sample_config().save_to(&path).unwrap();
    let before = fs::read(&path).unwrap();

    let error = Config::update_to(&path, |config| {
        config.phone.bind = "not-an-address".into();
        Ok(())
    })
    .unwrap_err();

    assert!(error.to_string().contains("parse phone bind"));
    assert_eq!(fs::read(&path).unwrap(), before);
}

#[test]
fn update_to_refuses_a_newer_config_before_editing() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let body = format!("version = {}\nfuture = true\n", CONFIG_VERSION + 1);
    fs::write(&path, &body).unwrap();

    let error = Config::update_to(&path, |config| {
        config.phone.enabled = false;
        Ok(())
    })
    .unwrap_err();

    assert!(error.to_string().contains("newer Mjolnir"));
    assert_eq!(fs::read_to_string(&path).unwrap(), body);
}

#[test]
fn version_one_podman_config_upgrades_to_isolated_workspace_storage() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        "version = 1\n\n[targets.podman]\nkind = \"local-podman\"\nimage = \"ubuntu:24.04\"\n",
    )
    .unwrap();

    let config = Config::load_from(&path).unwrap();

    assert_eq!(config.version, CONFIG_VERSION);
    let TargetTemplate::LocalPodman { container } = &config.targets["podman"] else {
        panic!("version-one Podman target changed kind")
    };
    assert_eq!(
        container.workspace_storage,
        PodmanWorkspaceStorage::PodmanVolume
    );
    assert!(fs::read_to_string(path).unwrap().starts_with("version = 1"));
}

#[test]
fn old_config_restores_scan_without_rewriting_until_save() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(&path, "version = 2\n").unwrap();

    let config = Config::load_from(&path).unwrap();
    assert_eq!(config.spinner, SpinnerStyle::Scan);
    assert_eq!(config.version, CONFIG_VERSION);
    assert_eq!(fs::read_to_string(&path).unwrap(), "version = 2\n");
    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(saved.starts_with(&format!("version = {CONFIG_VERSION}")));
    assert!(!saved.contains("spinner"));
}

#[test]
fn every_previous_config_version_upgrades_with_compatible_defaults() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    for version in 1..CONFIG_VERSION {
        fs::write(&path, format!("version = {version}\n")).unwrap();
        let config = Config::load_from(&path).unwrap();
        assert_eq!(config.version, CONFIG_VERSION);
        assert_eq!(config.theme, UiTheme::Midnight.into());
        assert!(!config.advanced.detailed_activity_clocks);
    }
}

#[test]
fn theme_preferences_upgrade_and_round_trip_without_replacing_other_settings() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let old = "version = 4\nshow_stopped_sessions = false\n";
    fs::write(&path, old).unwrap();
    let config = Config::load_from(&path).unwrap();
    assert_eq!(config.theme, UiTheme::Midnight.into());
    assert_eq!(config.version, CONFIG_VERSION);
    assert_eq!(fs::read_to_string(&path).unwrap(), old);

    for theme in ThemeChoice::all() {
        Config::update_to(&path, |config| {
            config.theme = theme;
            Ok(())
        })
        .unwrap();
        let mut expected = config.clone();
        expected.theme = theme;
        assert_eq!(Config::load_from(&path).unwrap(), expected);
    }
}

#[test]
fn legacy_dracula_theme_loads_and_saves_as_darcula() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        format!("version = {CONFIG_VERSION}\ntheme = \"dracula\"\n"),
    )
    .unwrap();

    let config = Config::load_from(&path).unwrap();
    assert_eq!(config.theme, UiTheme::Darcula.into());
    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(saved.contains("theme = \"darcula\""), "{saved}");
    assert!(!saved.contains("dracula"), "{saved}");
}

#[test]
fn raw_ssh_permissions_are_required_and_podman_rejects_them() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let mut config = sample_config();
    let container = match config.targets.remove("podman-default").unwrap() {
        TargetTemplate::LocalPodman { container } => container,
        _ => unreachable!(),
    };
    let ssh = SshConnection {
        host: "builder".into(),
        user: None,
        identity_file: None,
        extra_args: Vec::new(),
    };
    config.targets = BTreeMap::from([
        (
            "builder-guardian".into(),
            TargetTemplate::SshBare {
                ssh: ssh.clone(),
                permissions: PermissionMode::Guardian,
                workspace_prefix: default_named_machine_prefix(),
            },
        ),
        (
            "builder-yolo".into(),
            TargetTemplate::SshBare {
                ssh: ssh.clone(),
                permissions: PermissionMode::Yolo,
                workspace_prefix: default_named_machine_prefix(),
            },
        ),
        (
            "builder-podman".into(),
            TargetTemplate::SshPodman { ssh, container },
        ),
    ]);

    config.save_to(&path).unwrap();

    let body = fs::read_to_string(&path).unwrap();
    assert!(body.contains("permissions = \"guardian\""), "{body}");
    assert!(body.contains("permissions = \"yolo\""), "{body}");
    assert_eq!(body.matches("permissions = ").count(), 2, "{body}");
    // Saving names the host the three runtimes share, so the file that comes
    // back has the machine the in-memory config never spelled out.
    config.machines.insert(
        MachineId::new("builder").unwrap(),
        Machine::Ssh {
            ssh: SshConnection {
                host: "builder".into(),
                user: None,
                identity_file: None,
                extra_args: Vec::new(),
            },
            workspace_prefix: default_named_machine_prefix(),
            build_cache: None,
        },
    );
    assert_eq!(body.matches("[machines.builder]").count(), 1, "{body}");
    assert_eq!(Config::load_from(&path).unwrap(), config);

    fs::write(
        &path,
        "version = 1\n[targets.builder]\nkind = \"ssh-bare\"\nhost = \"builder\"\n",
    )
    .unwrap();
    let error = format!("{:#}", Config::load_from(&path).unwrap_err());
    assert!(error.contains("permissions"), "{error}");

    fs::write(
        &path,
        "version = 1\n[targets.builder]\nkind = \"ssh-podman\"\nhost = \"builder\"\npermissions = \"guardian\"\nimage = \"example.invalid/agent:latest\"\n",
    )
    .unwrap();
    let error = format!("{:#}", Config::load_from(&path).unwrap_err());
    assert!(error.contains("only applies to a bare runtime"), "{error}");
}

#[test]
fn missing_config_uses_clean_v1_defaults() {
    let directory = tempfile::tempdir().unwrap();
    let config = Config::load_from(&directory.path().join("missing.toml")).unwrap();
    assert_eq!(config, Config::default());
    assert!(config.phone.enabled);
    assert!(config.phone.tailscale_detect);
}

#[test]
fn omitted_phone_fields_enable_the_web_viewer_and_tailscale_detection() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(&path, "version = 1\n[phone]\nbind = \"127.0.0.1:4765\"\n").unwrap();

    let config = Config::load_from(&path).unwrap();

    assert!(config.phone.enabled);
    assert!(config.phone.tailscale_detect);
    assert_eq!(config.phone.bind, "127.0.0.1:4765");
}

#[test]
fn version_seven_profiles_upgrade_enabled_and_disabled_round_trips_explicitly() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        "version = 7\n[profiles.work]\nkind = \"codex\"\nhome = \"/profiles/work\"\n",
    )
    .unwrap();

    let mut config = Config::load_from(&path).unwrap();
    assert_eq!(config.version, CONFIG_VERSION);
    assert!(config.profiles["work"].enabled);
    assert_eq!(
        config
            .enabled_profiles()
            .map(|(id, _)| id)
            .collect::<Vec<_>>(),
        vec!["work"]
    );

    config.save_to(&path).unwrap();
    let enabled = fs::read_to_string(&path).unwrap();
    assert!(
        enabled.starts_with(&format!("version = {CONFIG_VERSION}")),
        "{enabled}"
    );
    assert!(!enabled.contains("enabled = true"), "{enabled}");

    config.profiles.get_mut("work").unwrap().enabled = false;
    config.save_to(&path).unwrap();
    let disabled = fs::read_to_string(&path).unwrap();
    assert!(disabled.contains("enabled = false"), "{disabled}");
    assert!(!Config::load_from(&path).unwrap().profiles["work"].enabled);
}

/// A runtime switched off stays configured and off through every save, so
/// detection, which adds only kinds a machine does not run yet, never adds
/// it back. That includes a standard local runtime, which the file names
/// only once the user switches it off.
#[test]
fn a_runtime_switched_off_stays_off_through_loads_saves_and_updates() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        "version = 18\n\
         [machines.box]\nkind = \"ssh\"\nhost = \"box.example.test\"\n\
         [targets.box]\nkind = \"bare\"\nmachine = \"box\"\nenabled = false\n\
         [targets.box-docker]\nkind = \"docker\"\nmachine = \"box\"\nimage = \"a:1\"\nenabled = false\n\
         [targets.box-podman]\nkind = \"podman\"\nmachine = \"box\"\nimage = \"a:1\"\nenabled = true\n",
    )
    .unwrap();

    let config = Config::load_from(&path).unwrap();
    assert_eq!(
        config.disabled_targets,
        BTreeSet::from(["box".to_owned(), "box-docker".to_owned()])
    );
    assert_eq!(
        config
            .enabled_targets()
            .map(|(id, _)| id)
            .collect::<Vec<_>>(),
        ["box-podman"]
    );
    let refusal = config.ensure_target_enabled("box-docker").unwrap_err();
    assert!(refusal.to_string().contains("turned off"), "{refusal:#}");

    // A fresh write names the switch only where it is off.
    let fresh = directory.path().join("fresh.toml");
    config.save_to(&fresh).unwrap();
    let saved = fs::read_to_string(&fresh).unwrap();
    assert!(
        saved.starts_with(&format!("version = {CONFIG_VERSION}")),
        "{saved}"
    );
    assert_eq!(saved.matches("enabled = false").count(), 2, "{saved}");
    assert!(!saved.contains("enabled = true"), "{saved}");
    assert_eq!(Config::load_from(&fresh).unwrap(), config);

    let (_, ()) = Config::update_with_local_targets_at(&path, |config| {
        config.disabled_targets.insert("docker".to_owned());
        Ok(())
    })
    .unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(saved.contains("[targets.docker]"), "{saved}");
    assert!(!saved.contains("[targets.podman]"), "{saved}");
    assert!(
        Config::load_from(&path)
            .unwrap()
            .with_local_targets()
            .enabled_target("docker")
            .is_none()
    );

    fs::write(
        &path,
        format!("version = {CONFIG_VERSION}\n[targets.x]\nkind = \"docker\"\nenabled = \"no\"\n"),
    )
    .unwrap();
    let error = Config::load_from(&path).unwrap_err();
    assert!(
        format!("{error:#}").contains("write true or false"),
        "{error:#}"
    );
}

/// The global `[subagents] enabled` switch was removed; whether a session
/// uses Mjolnir sub-agents is now stored per session. A config file left
/// over from before the removal must still load, and a save must drop the
/// key.
#[test]
fn a_legacy_subagents_enabled_key_still_loads_and_is_dropped_on_save() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        format!("version = {CONFIG_VERSION}\n[subagents]\nenabled = true\n"),
    )
    .unwrap();

    let mut config = Config::load_from(&path).unwrap();
    assert_eq!(config.subagents.max_concurrent, 8);

    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(!saved.contains("enabled"), "{saved}");
    assert!(!saved.contains("[subagents]"), "{saved}");
    assert_eq!(
        Config::load_from(&path).unwrap().subagents.max_concurrent,
        8
    );

    // Other settings in the same section survive the same round trip.
    config.subagents.max_concurrent = 4;
    config.save_to(&path).unwrap();
    assert_eq!(
        Config::load_from(&path).unwrap().subagents.max_concurrent,
        4
    );
    // A retained global section must drop the ignored key as well.
    let saved = std::fs::read_to_string(&path)
        .unwrap()
        .replace("[subagents]", "[subagents]\nenabled = true");
    std::fs::write(&path, saved).unwrap();
    Config::load_from(&path).unwrap().save_to(&path).unwrap();
    assert!(!std::fs::read_to_string(&path).unwrap().contains("enabled"));
}

#[test]
fn version_eight_enables_parent_only_subagents_by_default() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        "version = 8\n[profiles.work]\nkind = \"codex\"\nhome = \"/profiles/work\"\n",
    )
    .unwrap();

    let config = Config::load_from(&path).unwrap();

    assert_eq!(config.version, CONFIG_VERSION);
    assert_eq!(config.subagents.max_concurrent, 8);
}

#[test]
fn legacy_global_cache_opt_out_is_saved_on_each_machine_without_other_edits() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    for version in [12, 13] {
        let source = format!(
            r#"# Keep my configuration notes.
version = {version}
[build_cache]
enabled = false
[machines.builder]
kind = "ssh"
host = "builder.example.com" # Keep this host note.
[machines.builder.build_cache]
enabled = true
max_total_size = "50GiB"
target_max_size = "10GB"
directory = "/cache"
[machines.other]
kind = "ssh"
host = "other.example.com"
[targets.podman]
kind = "podman"
[targets.remote]
kind = "docker"
machine = "builder"
"#
        );
        fs::write(&path, &source).unwrap();
        let config = Config::load_from(&path).unwrap();
        assert_eq!(config.version, CONFIG_VERSION);
        assert_eq!(
            fs::read_to_string(&path).unwrap(),
            source,
            "load is read-only"
        );
        for id in ["local", "builder", "other"] {
            assert_eq!(
                config.machines[id].build_cache().unwrap().enabled,
                Some(false)
            );
        }
        let cache = config.machines["builder"].build_cache().unwrap();
        assert_eq!(cache.max_total_size.as_deref(), Some("50GiB"));
        assert_eq!(cache.directory.as_deref(), Some(Path::new("/cache")));
        for target in config.targets.values() {
            let (TargetTemplate::LocalPodman { container }
            | TargetTemplate::SshDocker { container, .. }) = target
            else {
                panic!("container runtime")
            };
            assert_eq!(container.build_cache.as_ref().unwrap().enabled, Some(false));
        }
        config.save_to(&path).unwrap();
        let saved = fs::read_to_string(&path).unwrap();
        assert!(!saved.contains("[build_cache]"), "{saved}");
        assert!(saved.contains("# Keep my configuration notes."), "{saved}");
        assert!(saved.contains("# Keep this host note."), "{saved}");
        assert_eq!(Config::load_from(&path).unwrap(), config, "{saved}");
        config.save_to(&path).unwrap();
        assert_eq!(fs::read_to_string(&path).unwrap(), saved);
    }
}

#[test]
fn cache_opt_out_migration_covers_implicit_local_and_all_older_config_versions() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    for version in 1..=13 {
        fs::write(
            &path,
            format!("version = {version}\n[build_cache]\nenabled = false\n"),
        )
        .unwrap();
        let mut config = Config::load_from(&path).unwrap();
        assert_eq!(
            config.machines["local"].build_cache().unwrap().enabled,
            Some(false)
        );
        config.save_to(&path).unwrap();
        assert_eq!(Config::load_from(&path).unwrap(), config);
        // A newly added machine uses the normal default, not a hidden veto.
        config.machines.insert(
            MachineId::new("new").unwrap(),
            serde_json::from_value(serde_json::json!({"kind":"ssh", "host":"new.example.com"}))
                .unwrap(),
        );
        config.save_to(&path).unwrap();
        assert!(
            Config::load_from(&path).unwrap().machines["new"]
                .build_cache()
                .is_none()
        );
    }
}

#[test]
fn enabled_or_absent_legacy_global_cache_keeps_machine_policy() {
    for legacy in ["", "[build_cache]\nenabled = true\n"] {
        let config: Config = toml::from_str(&format!(
            r#"version = 13
{legacy}
[machines.off]
kind = "ssh"
host = "off.example.com"
[machines.off.build_cache]
enabled = false
[machines.on]
kind = "ssh"
host = "on.example.com"
[machines.on.build_cache]
enabled = true
"#
        ))
        .unwrap();
        assert!(!config.machines.contains_key("local"));
        assert_eq!(
            config.machines["off"].build_cache().unwrap().enabled,
            Some(false)
        );
        assert_eq!(
            config.machines["on"].build_cache().unwrap().enabled,
            Some(true)
        );
        let saved = toml::to_string_pretty(&config).unwrap();
        assert!(!saved.contains("[build_cache]"));
        assert_eq!(toml::from_str::<Config>(&saved).unwrap(), config);
    }
}

#[test]
fn legacy_global_cache_opt_out_is_applied_after_fused_target_conversion() {
    let source = format!("{VERSION_TEN_CONFIG}\n[build_cache]\nenabled = false\n");
    let config: Config = toml::from_str(&source).unwrap();
    for id in ["local", "builder.example.com"] {
        assert_eq!(
            config.machines[id].build_cache().unwrap().enabled,
            Some(false)
        );
    }
    assert_eq!(
        config.machines["local"]
            .build_cache()
            .unwrap()
            .max_total_size
            .as_deref(),
        Some("50GiB")
    );
    assert!(config.machines["aws"].build_cache().is_none());
    for target in config.targets.values() {
        match target {
            TargetTemplate::LocalPodman { container }
            | TargetTemplate::LocalDocker { container }
            | TargetTemplate::SshPodman { container, .. } => {
                assert_eq!(container.build_cache.as_ref().unwrap().enabled, Some(false));
            }
            _ => {}
        }
    }
    assert_eq!(
        toml::from_str::<Config>(&toml::to_string_pretty(&config).unwrap()).unwrap(),
        config
    );
}

#[test]
fn saving_can_reenable_one_machine_during_global_cache_migration() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(&path, "version = 13\n[build_cache]\nenabled = false\n").unwrap();
    let mut config = Config::load_from(&path).unwrap();
    config.machines.insert(
        MachineId::new("local").unwrap(),
        Machine::Local { build_cache: None },
    );
    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(!saved.contains("build_cache"), "{saved}");
    assert!(
        !Config::load_from(&path)
            .unwrap()
            .machines
            .contains_key("local")
    );
}

#[test]
fn legacy_build_budgets_are_ignored_without_changing_host_placement() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    for legacy in [
        serde_json::json!({"max_size": "500GiB", "target_max_size": "250GiB"}),
        serde_json::json!({"max_size": [false], "target_max_size": {"invalid": true}}),
    ] {
        let mut settings = legacy;
        settings["enabled"] = serde_json::json!(false);
        settings["directory"] = serde_json::json!("/cache");
        let cache: TargetBuildCache = serde_json::from_value(settings.clone()).unwrap();
        cache.validate("builder").unwrap();
        assert_eq!(cache.enabled, Some(false));
        assert_eq!(cache.directory.as_deref(), Some(Path::new("/cache")));
        assert_eq!(cache.max_total_size, None);
        let source = toml::to_string(&serde_json::json!({
            "version": CONFIG_VERSION,
            "machines": {"builder": {
                "kind": "ssh", "host": "builder.example.com", "build_cache": settings
            }}
        }))
        .unwrap();
        fs::write(&path, &source).unwrap();
        let config = Config::load_from(&path).unwrap();
        assert_eq!(config.machines["builder"].build_cache(), Some(&cache));
        let serialized = serde_json::to_value(&cache).unwrap();
        assert!(serialized.get("max_size").is_none());
        assert!(serialized.get("target_max_size").is_none());
        settings["max_total_size"] = serde_json::json!("2TB");
        let reset: TargetBuildCache = serde_json::from_value(settings).unwrap();
        assert_eq!(reset.max_total_size.as_deref(), Some("2TB"));
    }
    fs::write(
        &path,
        format!(
            "version = {CONFIG_VERSION}\n[machines.builder]\nkind = \"ssh\"\n\
             host = \"builder.example.com\"\n[machines.builder.build_cache]\n\
             max_totl_size = \"2TB\"\n"
        ),
    )
    .unwrap();
    let refusal = format!("{:#}", Config::load_from(&path).unwrap_err());
    assert!(
        refusal.contains("`machines.builder.build_cache.max_totl_size`"),
        "{refusal}"
    );
    fs::write(
        &path,
        format!(
            "version = {CONFIG_VERSION}\n[targets.cached]\nkind = \"podman\"\n\
             [targets.cached.build_cache]\nenabeld = true\n"
        ),
    )
    .unwrap();
    let refusal = format!("{:#}", Config::load_from(&path).unwrap_err());
    assert!(
        refusal.contains("`targets.cached.build_cache.enabeld`"),
        "{refusal}"
    );
    // A kind without the setting never read the table, so it still loads.
    fs::write(
        &path,
        format!(
            "version = {CONFIG_VERSION}\n[machines.ec2]\nkind = \"aws-ec2\"\n\
             region = \"us-east-1\"\nlaunch_template = \"lt\"\nssh_user = \"ubuntu\"\n\
             [machines.ec2.build_cache]\nold_knob = 1\n\
             [targets.plain]\nkind = \"bare\"\n[targets.plain.build_cache]\nold_knob = 1\n"
        ),
    )
    .unwrap();
    Config::load_from(&path).unwrap();
}

#[test]
fn legacy_subagent_profile_allowlist_loads_and_is_dropped_on_save() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        format!("version = {CONFIG_VERSION}\n[subagents.eligible_profiles]\nmissing = true\n"),
    )
    .unwrap();
    let config = Config::load_from(&path).unwrap();
    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(!saved.contains("eligible_profiles"), "{saved}");
}

// Hard-won: dcc60664: a disabled eligible profile stopped every mj command
#[test]
fn a_disabled_profile_loads_instead_of_failing() {
    // Disabled profiles do not stop the daemon from starting.
    let config = toml::from_str::<Config>(&format!(
        "version = {CONFIG_VERSION}\n\
         [subagents.eligible_profiles]\nwork = true\n\
         [profiles.work]\nenabled = false\nkind = \"grok\"\nhome = \"/profiles/work\"\n"
    ))
    .unwrap();
    config.validate().unwrap();
    assert!(!config.profiles["work"].enabled);
}

#[test]
fn legacy_review_keys_and_session_records_preserve_partial_overrides() {
    let legacy: ReviewConfig = toml::from_str(
        "trigger = 'turn'\ncount = 4\nprofile = 'old'\nmodel = 'gpt-6-terra'\neffort = 'high'\n",
    )
    .unwrap();
    assert_eq!(legacy.reviewers.len(), MAX_REVIEWERS);
    assert!(!toml::to_string(&legacy).unwrap().contains("profile"));
    let session: SessionReview = serde_json::from_str(
        r#"{"mode":"turn","count":3,"model":"gpt-6-terra","effort":"high","tier":"old"}"#,
    )
    .unwrap();
    assert_eq!(legacy.for_session(Some(&session)).reviewers.len(), 3);
    let saved = serde_json::to_string(&session).unwrap();
    assert!(!saved.contains("reviewers"));
    assert!(saved.contains("count"));
    assert!(!saved.contains("tier"));
    let count_only: SessionReview = serde_json::from_str(r#"{"mode":"turn","count":1}"#).unwrap();
    assert_eq!(legacy.for_session(Some(&count_only)).reviewers.len(), 1);
    let effort_only: SessionReview =
        serde_json::from_str(r#"{"mode":"turn","effort":"low"}"#).unwrap();
    assert!(
        legacy
            .for_session(Some(&effort_only))
            .reviewers
            .iter()
            .all(|reviewer| reviewer.effort.as_deref() == Some("low"))
    );
    let model_only: SessionReview =
        serde_json::from_str(r#"{"mode":"turn","model":"other"}"#).unwrap();
    assert!(
        legacy
            .for_session(Some(&model_only))
            .reviewers
            .iter()
            .all(|reviewer| reviewer.model == "other")
    );
    assert!(
        legacy
            .for_session(Some(&model_only))
            .reviewers
            .iter()
            .all(|reviewer| reviewer.effort.as_deref() == Some("high"))
    );
    let auto_config = ReviewConfig::legacy_default();
    let effective = auto_config.for_session(Some(&model_only));
    assert!(!effective.is_legacy());
    assert_eq!(effective.reviewers.len(), 2);
    let pending = vec![
        SubagentChoice {
            model: "default".into(),
            effort: None
        };
        2
    ];
    assert_eq!(
        apply_legacy_override(
            &pending,
            Some(std::num::NonZeroUsize::new(1).unwrap()),
            None,
            None,
            &auto_config
        )
        .len(),
        1
    );
    assert!(
        apply_legacy_override(&pending, None, None, Some(&"high".into()), &auto_config)
            .iter()
            .all(|choice| choice.effort.as_deref() == Some("high"))
    );
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&serde_json::to_string(&count_only).unwrap())
            .unwrap(),
        serde_json::json!({"mode":"push","count":1})
    );
    let auto: ReviewConfig = toml::from_str("enabled = true\ncount = 2\n").unwrap();
    assert!(auto.reviewers.is_empty());
}

#[test]
fn explicit_web_viewer_opt_out_survives_serialization() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let mut config = Config::default();
    config.phone.enabled = false;
    config.phone.tailscale_detect = false;

    config.save_to(&path).unwrap();
    let body = fs::read_to_string(&path).unwrap();

    assert!(body.contains("enabled = false"), "{body}");
    assert!(body.contains("tailscale_detect = false"), "{body}");
    assert_eq!(Config::load_from(&path).unwrap(), config);
}

#[test]
fn phone_config_requires_tls_off_loopback_and_complete_key_pairs() {
    let mut config = Config::default();
    config.phone.enabled = true;
    config.phone.bind = "0.0.0.0:3765".into();
    assert!(config.validate().unwrap_err().to_string().contains("TLS"));

    config.phone.tls_cert = Some(PathBuf::from("certificate.pem"));
    assert!(config.validate().unwrap_err().to_string().contains("both"));
    config.phone.tls_key = Some(PathBuf::from("private-key.pem"));
    config.validate().unwrap();
}

#[test]
fn empty_config_uses_clean_v1_defaults() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(&path, "\n\t").unwrap();
    let loaded = Config::load_from(&path).unwrap();
    assert!(!loaded.review.is_legacy());
    assert_eq!(loaded.review.trigger(), ReviewTrigger::Off);
}

#[test]
fn legacy_auto_survives_unrelated_saves_and_json_drafts() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        format!("version = {}\n[review]\ntrigger = 'turn'\n", CONFIG_VERSION),
    )
    .unwrap();
    let mut config = Config::load_from(&path).unwrap();
    assert!(config.review.is_legacy());
    config.phone.enabled = false;
    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(!saved.contains("reviewers"), "{saved}");
    let json = serde_json::to_string(&config).unwrap();
    assert!(!json.contains("reviewers"), "{json}");
    assert!(
        serde_json::from_str::<Config>(&json)
            .unwrap()
            .review
            .is_legacy()
    );
    config.review.clear_legacy();
    config.save_to(&path).unwrap();
    assert!(
        fs::read_to_string(&path)
            .unwrap()
            .contains("reviewers = []")
    );
    assert!(!Config::load_from(&path).unwrap().review.is_legacy());
}

#[test]
fn legacy_profile_count_and_effort_survive_unrelated_save() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        format!(
            "version = {CONFIG_VERSION}\n[review]\ntrigger = 'push'\ncount = 3\nprofile = 'claude'\neffort = 'high'\n"
        ),
    )
    .unwrap();
    let mut config = Config::load_from(&path).unwrap();
    assert!(config.review.is_legacy());
    config.phone.enabled = false;
    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(saved.contains("count = 3"));
    assert!(saved.contains("profile = "));
    assert!(saved.contains("effort = "));
    assert!(!saved.contains("reviewers"));
    assert_eq!(Config::load_from(&path).unwrap().review, config.review);
}

#[test]
fn a_newer_config_is_refused_without_touching_the_file() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let body = format!(
        "version = {}\nsetting_from_the_future = true\n",
        CONFIG_VERSION + 1
    );
    fs::write(&path, &body).unwrap();

    let error = Config::load_from(&path).unwrap_err().to_string();

    assert!(error.contains("newer Mjolnir"), "{error}");
    assert_eq!(fs::read_to_string(&path).unwrap(), body);
}

#[test]
fn a_newer_config_written_after_load_still_blocks_a_save() {
    // Another Hel may upgrade the file between this build's load and its
    // save; the save must re-check the file rather than trust its marker.
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let config = sample_config();
    config.save_to(&path).unwrap();

    let body = format!("version = {}\n", CONFIG_VERSION + 1);
    fs::write(&path, &body).unwrap();

    let error = config.save_to(&path).unwrap_err().to_string();
    assert!(error.contains("newer Mjolnir"), "{error}");
    assert_eq!(fs::read_to_string(&path).unwrap(), body);
}

/// A hand-written config.toml without its `version` line stopped `mj` with
/// the raw TOML error "missing field `version`", which did not say what to
/// add (launch finding R14-4, reverify-14 tmux/026).
// Hard-won: 0870826d: R14-4 left hand-written config users with a generic missing-version error
#[test]
fn a_config_without_a_version_names_the_line_to_add() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        "[profiles.codex]\nkind = \"codex\"\nhome = \"/nonexistent\"\n",
    )
    .unwrap();

    let error = Config::load_from(&path).unwrap_err();
    assert_eq!(
        format!("{error:#}"),
        format!(
            "{}: config.toml needs a `version = {CONFIG_VERSION}` line at the top (the current \
             configuration schema); see https://mjolnir.brokk.ai/configuration/",
            path.display()
        )
    );

    // Any other parse error keeps the parser's words after the file's path.
    fs::write(
        &path,
        format!("version = {CONFIG_VERSION}\n[profiles.codex\n"),
    )
    .unwrap();
    let error = Config::load_from(&path).unwrap_err();
    assert!(matches!(
        error.downcast_ref::<ConfigLoadError>(),
        Some(ConfigLoadError::Toml {
            location: Some((2, 16)),
            ..
        })
    ));
    let error = format!("{error:#}");
    assert!(
        error.starts_with(&format!("parse Mjolnir config {}: ", path.display())),
        "{error}"
    );
    assert!(error.contains("TOML parse error"), "{error}");
}

#[test]
fn schema_error_locations_only_refer_to_the_config_on_disk() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    for (profiles, location) in [
        ("", Some((3, 11))),
        ("\n[profiles.retired]\nkind = \"mimo\"\n", None),
    ] {
        fs::write(
            &path,
            format!("version = {CONFIG_VERSION}\n[guardian]\nenabled = \"false\"\n{profiles}"),
        )
        .unwrap();
        let error = Config::load_from(&path).unwrap_err();
        let config_error = error.downcast_ref::<ConfigLoadError>().unwrap();
        assert!(
            matches!(config_error, ConfigLoadError::Schema { .. }),
            "{error:#}"
        );
        assert_eq!(config_error.location(), location, "{error:#}");
    }
}

#[test]
fn removed_profile_overrides_have_an_actionable_error() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        "version = 1\n[profiles.codex]\nkind = \"codex\"\nhome = \"/tmp/codex\"\nmodel = \"gpt-old\"\n",
    )
    .unwrap();
    let error = Config::load_from(&path).unwrap_err().to_string();
    assert!(error.contains("`model` is no longer supported"));
    assert!(error.contains("/config"));
}

/// A config an earlier release wrote can hold a MiMo Code profile, possibly
/// chosen as the reviewer. The file must still load with every other
/// profile; the reviewer model remains usable through another enabled profile.
#[test]
fn a_profile_for_a_removed_harness_is_dropped_without_failing_the_config() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        format!(
            "version = {CONFIG_VERSION}\n\
             [review]\ntrigger = \"turn\"\nprofile = \"mimo\"\nmodel = \"mimo-v2\"\n\
             [profiles.mimo]\nkind = \"mimo\"\nhome = \"/tmp/mimocode\"\n\
             [profiles.codex]\nkind = \"codex\"\nhome = \"/tmp/codex\"\n"
        ),
    )
    .unwrap();

    let loaded = Config::load_from(&path).expect("the config must still load");
    assert_eq!(loaded.profiles.keys().collect::<Vec<_>>(), ["codex"]);
    assert_eq!(loaded.review.trigger(), ReviewTrigger::Push);
    assert_eq!(loaded.review.reviewers[0].model, "mimo-v2");

    loaded.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(saved.contains("mimo-v2"));
    assert!(!saved.contains("profile = \"mimo\""));
}

#[test]
fn profile_cannot_override_its_isolated_home() {
    let mut config = sample_config();
    config
        .profiles
        .get_mut("codex-1")
        .unwrap()
        .environment
        .insert("CODEX_HOME".into(), "/shared-and-racy".into());
    assert!(
        config
            .validate()
            .unwrap_err()
            .to_string()
            .contains("must use `home`")
    );
}

#[test]
fn dsh_profile_cannot_redirect_the_native_runtime_home() {
    let profile = HarnessProfile {
        environment: BTreeMap::from([("DSH_ACP_DSH_HOME".into(), "/shared-and-racy".into())])
            .into(),
        ..HarnessProfile::new(HarnessKind::Dsh, PathBuf::from("/home/test/.dsh"))
    };
    let error = profile.validate("dsh").unwrap_err().to_string();
    assert!(
        error.contains("must not set DSH_ACP_DSH_HOME")
            && error.contains("native DSH state lives under the profile home"),
        "{error}"
    );
}

// Hard-won: 02e00ba4: named instances collided on the default viewer port and API commands stopped
#[test]
fn named_instances_default_to_their_own_stable_viewer_port() {
    assert_eq!(default_phone_bind_for(None), "127.0.0.1:3765");
    let port = |name: &str| -> u16 {
        let bind: std::net::SocketAddr = default_phone_bind_for(Some(name)).parse().unwrap();
        assert!(bind.ip().is_loopback(), "{name} binds beyond loopback");
        bind.port()
    };
    let launch = port("launch-i1");
    assert_eq!(
        launch,
        port("launch-i1"),
        "the default must survive restarts"
    );
    assert!(
        (INSTANCE_VIEWER_PORTS).contains(&launch),
        "{launch} is outside the documented range"
    );
    assert_ne!(launch, 3765);
    assert_ne!(port("dev"), port("dev-2"));
}

#[test]
fn instance_names_accept_single_segment_identifiers() {
    for valid in ["dev", "dev-2", "x.y_z", "A1", "a".repeat(64).as_str()] {
        assert!(is_valid_instance_name(valid), "rejects valid {valid:?}");
    }
}

#[test]
fn instance_names_reject_empty_and_path_escapes() {
    for invalid in [
        "",
        "   ",
        ".",
        "..",
        "dev/dev",
        "../evil",
        "..\\evil",
        "has space",
        "semi;colon",
        "uniçode",
        "a".repeat(65).as_str(),
    ] {
        assert!(
            !is_valid_instance_name(invalid),
            "accepts invalid {invalid:?}"
        );
    }
}

#[test]
fn apply_instance_flag_rejects_bad_names_without_touching_the_environment() {
    // Validation runs before any environment mutation, so these cases
    // cannot leak state even though the environment is process-global.
    for invalid in ["", "../evil", "has space"] {
        let error = apply_instance_flag(Some(invalid)).unwrap_err();
        assert!(
            error.to_string().contains("invalid instance id"),
            "unexpected error for {invalid:?}: {error:#}"
        );
    }
}

// Hard-won: 4ce2f9a7: test data directory overrides could read or write the user session index
#[test]
fn an_overridden_data_directory_gets_its_own_session_index() {
    let default = PathBuf::from("/home/user/.local/share/mjolnir");
    // Without the override the user's own index is the right one.
    assert_eq!(session_index_dir_for(None, None, &default), None);
    let overridden = std::ffi::OsString::from("/tmp/lab/data");
    assert_eq!(
        session_index_dir_for(None, Some(overridden.as_os_str()), &default),
        Some(PathBuf::from("/tmp/lab/data/sessionwiki")),
        "a daemon with its own data directory indexes into its own directory"
    );
    let chosen = std::ffi::OsString::from("/tmp/elsewhere");
    assert_eq!(
        session_index_dir_for(
            Some(chosen.as_os_str()),
            Some(overridden.as_os_str()),
            &default
        ),
        None,
        "an explicit choice is never overridden"
    );
}

// Hard-won: a daemon started with MJ_DATA_DIR set to the default directory used a stale private index
#[test]
fn an_override_naming_the_default_data_directory_shares_the_user_index() {
    let default = PathBuf::from("/home/user/.local/share/mjolnir");
    for same in [
        "/home/user/.local/share/mjolnir",
        "/home/user/.local/share/mjolnir/",
    ] {
        assert_eq!(
            session_index_dir_for(None, Some(std::ffi::OsStr::new(same)), &default),
            None,
            "{same} is the default data directory, not an isolated one"
        );
    }
}

// A copied data directory must keep its ownership identity, and an existing
// store that upgrades in place must keep the identity its workers carry.
#[test]
fn instance_identity_is_seeded_once_and_follows_a_copied_directory() {
    let root = tempfile::tempdir().unwrap();
    let fresh = root.path().join("fresh");
    let first = ensure_instance_identity_at(None, &fresh).unwrap();
    assert_eq!(first.as_str().len(), 16);
    assert_ne!(
        first.as_str(),
        legacy_instance_identity_for(None, &fresh),
        "a new store gets a random identity, not the path hash"
    );
    assert_eq!(ensure_instance_identity_at(None, &fresh).unwrap(), first);
    assert_eq!(
        ensure_instance_identity_at(Some("other-name"), &fresh).unwrap(),
        first,
        "an existing identity is never replaced"
    );
    let copy = root.path().join("copy");
    fs::create_dir(&copy).unwrap();
    fs::copy(
        DataLayout::at(fresh.clone()).instance_identity(),
        DataLayout::at(copy.clone()).instance_identity(),
    )
    .unwrap();
    assert_eq!(ensure_instance_identity_at(None, &copy).unwrap(), first);

    for existing in ["mj.sqlite3", "workers"] {
        let store = root.path().join(format!("store-{existing}"));
        fs::create_dir(&store).unwrap();
        let marker = store.join(existing);
        if existing == "workers" {
            fs::create_dir(&marker).unwrap();
        } else {
            fs::write(&marker, b"").unwrap();
        }
        assert_eq!(
            ensure_instance_identity_at(None, &store).unwrap().as_str(),
            legacy_instance_identity_for(None, &store),
            "an existing store keeps the identity its workers were stamped with"
        );
    }

    let named = root.path().join("named");
    assert_eq!(
        ensure_instance_identity_at(Some("qa0916"), &named).unwrap(),
        "qa0916"
    );
}

// Hard-won: 18de1bb4: recovery could act on workers belonging to another instance
#[test]
fn legacy_instance_identity_prefers_a_valid_instance_name() {
    let dir = Path::new("/home/user/.local/share/mjolnir");
    assert_eq!(legacy_instance_identity_for(Some("qa0916"), dir), "qa0916");
    assert_eq!(
        legacy_instance_identity_for(Some("../escape"), dir),
        legacy_instance_identity_for(None, dir),
        "an invalid name falls back to the data-dir fingerprint"
    );
}

// Hard-won: 18de1bb4: recovery could act on workers belonging to another instance
#[test]
fn legacy_instance_identity_fingerprints_the_data_dir_stably() {
    let first = legacy_instance_identity_for(None, Path::new("/srv/mj/one"));
    let same = legacy_instance_identity_for(None, Path::new("/srv/mj/one"));
    let other = legacy_instance_identity_for(None, Path::new("/srv/mj/two"));
    assert_eq!(first, same);
    assert_ne!(first, other);
    assert_eq!(first.len(), 16);
    assert!(
        first
            .bytes()
            .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
    );
}

#[test]
fn instance_directories_nest_under_instances_and_reject_escapes() {
    let base = PathBuf::from("/base/mjolnir");
    assert_eq!(
        with_instance_dir(base.clone(), Some("dev")),
        PathBuf::from("/base/mjolnir/instances/dev")
    );
    assert_eq!(with_instance_dir(base.clone(), None), base);
    // An invalid name never becomes a path segment, even if a future
    // caller skips startup validation: it falls back to the base directory.
    assert_eq!(with_instance_dir(base.clone(), Some("../evil")), base);
    assert_eq!(with_instance_dir(base.clone(), Some("")), base);
}

// Hard-won: f7272bb0: a development build migrated the live store and replaced its daemon
#[test]
fn development_builds_may_not_control_the_default_store() {
    let root = tempfile::tempdir().unwrap();
    let default_store = root.path().join("share/mjolnir");
    let named_store = default_store.join("instances/dev");
    fs::create_dir_all(&named_store).unwrap();
    let profile = root
        .path()
        .join("checkout/target/x86_64-unknown-linux-musl/release");
    fs::create_dir_all(profile.join(".fingerprint")).unwrap();
    fs::create_dir_all(profile.join("deps")).unwrap();
    let installed = root.path().join("cargo/bin/mj");
    fs::create_dir_all(installed.parent().unwrap()).unwrap();

    for executable in [
        profile.join("mj"),
        // Linux names a rebuilt executable this way through /proc/self/exe.
        profile.join("mj (deleted)"),
        profile.join("deps/mj-0123456789abcdef"),
    ] {
        assert_eq!(
            development_build_controlling_default_store(
                &executable,
                &default_store,
                &default_store
            ),
            Some(profile.as_path()),
            "{}",
            executable.display()
        );
        // The same store reached through a different spelling is still the default.
        assert!(
            development_build_controlling_default_store(
                &executable,
                &default_store.join("instances/.."),
                &default_store
            )
            .is_some()
        );
        assert_eq!(
            development_build_controlling_default_store(&executable, &named_store, &default_store),
            None
        );
    }
    assert_eq!(
        development_build_controlling_default_store(&installed, &default_store, &default_store),
        None
    );
}

/// The version 10 file from the plan's acceptance step, and what saving it
/// writes back.
const VERSION_TEN_CONFIG: &str = r#"version = 10

[targets.localhost]
kind = "local-bare"

[targets.podman]
kind = "local-podman"
image = "example.invalid/agent:latest"

[targets.podman.build_cache]
max_total_size = "50GiB"

[targets.docker]
kind = "local-docker"
image = "example.invalid/agent:latest"

[targets.builder]
kind = "ssh-bare"
host = "builder.example.com"
permissions = "guardian"

[targets.builder-podman]
kind = "ssh-podman"
host = "builder.example.com"
image = "example.invalid/agent:latest"

[targets.aws]
kind = "aws-ec2"
region = "us-east-1"
launch_template = "lt-0123"
ssh_user = "ubuntu"
"#;

#[test]
fn a_version_ten_config_becomes_machines_and_runtimes_on_the_next_save() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    fs::write(&path, VERSION_TEN_CONFIG).unwrap();

    let config = Config::load_from(&path).unwrap();
    assert!(config.enabled_target("aws").is_none());
    assert!(!config.enabled_targets().any(|(id, _)| id == "aws"));
    assert!(
        config
            .ensure_target_enabled("aws")
            .unwrap_err()
            .to_string()
            .contains(LEGACY_EC2_TARGET_NOTICE)
    );
    assert_eq!(config.version, CONFIG_VERSION);
    assert_eq!(
        config.machines.keys().collect::<Vec<_>>(),
        ["aws", "builder.example.com", "local"]
    );
    let cache = TargetBuildCache {
        enabled: None,
        directory: None,
        tools_directory: None,
        max_total_size: Some("50GiB".into()),
        ..Default::default()
    };
    assert_eq!(
        config.machines["local"],
        Machine::Local {
            build_cache: Some(cache.clone())
        }
    );
    // Both local container runtimes now share the one host cache.
    for id in ["podman", "docker"] {
        let (TargetTemplate::LocalPodman { container } | TargetTemplate::LocalDocker { container }) =
            &config.targets[id]
        else {
            panic!("{id} changed kind")
        };
        assert_eq!(container.build_cache.as_ref(), Some(&cache));
    }
    assert_eq!(config.targets["localhost"], TargetTemplate::LocalBare);
    assert!(matches!(
        config.targets["builder"],
        TargetTemplate::SshBare {
            permissions: PermissionMode::Guardian,
            ..
        }
    ));
    assert!(matches!(
        config.targets["aws"],
        TargetTemplate::AwsEc2 { .. }
    ));

    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    println!("{saved}");
    assert!(
        saved.starts_with(&format!("version = {CONFIG_VERSION}")),
        "{saved}"
    );
    for expected in [
        "[machines.local]",
        "[machines.local.build_cache]",
        "max_total_size = \"50GiB\"",
        "[machines.\"builder.example.com\"]",
        "kind = \"ssh\"",
        "host = \"builder.example.com\"",
        "[machines.aws]",
        "kind = \"aws-ec2\"",
        "[targets.localhost]\nkind = \"bare\"\n",
        "[targets.podman]\nkind = \"podman\"\n",
        "machine = \"builder.example.com\"",
    ] {
        assert!(saved.contains(expected), "missing {expected:?} in {saved}");
    }
    assert!(!saved.contains("local-podman"), "{saved}");
    assert_eq!(saved.matches("build_cache").count(), 1, "{saved}");
    // A second load of the rewritten file is the same configuration.
    assert_eq!(Config::load_from(&path).unwrap(), config);
}

#[test]
fn an_apple_container_runtime_names_an_ssh_machine_and_survives_a_round_trip() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let source = format!(
        r#"version = {CONFIG_VERSION}
[machines.mac]
kind = "ssh"
host = "mac.example.com"
[targets.mac-apple]
kind = "apple-container"
machine = "mac"
image = "example.invalid/agent:latest"
[machines.ec2]
kind = "ssh"
host = "ec2.example.com"
[targets.ec2-nitro]
kind = "nitro"
machine = "ec2"
"#
    );
    fs::write(&path, &source).unwrap();
    let config = Config::load_from(&path).unwrap();
    // A Nitro sandbox is the same shape: a stored `nitro` runtime on an SSH
    // machine fuses into the remote kind, and a saved file never mentions it.
    let TargetTemplate::SshNitro { ssh, container } = &config.targets["ec2-nitro"] else {
        panic!("nitro on an ssh machine must fuse into the remote kind");
    };
    assert_eq!(ssh.host, "ec2.example.com");
    assert_eq!(container.image, DEFAULT_SESSION_IMAGE);
    assert_eq!(runtime_kind_name(&config.targets["ec2-nitro"]), "nitro");
    assert_eq!(config.targets["ec2-nitro"].kind_name(), "ssh-nitro");
    assert!(config.targets["ec2-nitro"].execution_policy() == ExecutionPolicy::Unconstrained);
    let guardian = GuardianConfig {
        container_permissions: PermissionMode::Guardian,
        ..Default::default()
    };
    let recorded = crate::state::TargetRuntimeSettings::from_template_with_guardian(
        &config.targets["ec2-nitro"],
        &guardian,
    );
    assert_eq!(
        recorded.execution_policy,
        ExecutionPolicy::ConfiguredApprovals
    );
    assert_eq!(
        crate::state::TargetRuntimeSettings::from(&config.targets["ec2-nitro"]).execution_policy,
        ExecutionPolicy::Unconstrained
    );
    assert!(super::container_memory_is_hard_limit(
        &config.targets["ec2-nitro"]
    ));
    fs::write(&path, format!("{source}memory_hard_limit = false\n")).unwrap();
    let error = Config::load_from(&path).unwrap_err();
    assert!(format!("{error:#}").contains("cannot disable memory_hard_limit"));
    fs::write(&path, format!("{source}memory_hard_limit = true\n")).unwrap();
    let strict = Config::load_from(&path).unwrap();
    strict.save_to(&path).unwrap();
    assert_eq!(Config::load_from(&path).unwrap().targets, strict.targets);
    // No machine can host a sandbox but an SSH one.
    fs::write(
        directory.path().join("local.toml"),
        format!(
            "version = {CONFIG_VERSION}\n[targets.here]\nkind = \"nitro\"\nmachine = \"local\"\n"
        ),
    )
    .unwrap();
    let error = Config::load_from(&directory.path().join("local.toml")).unwrap_err();
    assert!(
        format!("{error:#}").contains("runs on an SSH machine"),
        "{error:#}"
    );
    let TargetTemplate::SshAppleContainer { ssh, container } = &config.targets["mac-apple"] else {
        panic!("apple-container on an ssh machine must fuse into the remote kind");
    };
    assert_eq!(ssh.host, "mac.example.com");
    assert_eq!(container.image, "example.invalid/agent:latest");
    // The runtime half is still `apple-container`, so a saved file never
    // mentions the fused kind.
    assert_eq!(
        runtime_kind_name(&config.targets["mac-apple"]),
        "apple-container"
    );
    config.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(saved.contains("kind = \"apple-container\""), "{saved}");
    assert!(saved.contains("machine = \"mac\""), "{saved}");
    assert!(!saved.contains("ssh-apple-container"), "{saved}");
    assert!(saved.contains("kind = \"nitro\""), "{saved}");
    assert!(!saved.contains("ssh-nitro"), "{saved}");
    assert_eq!(Config::load_from(&path).unwrap().targets, config.targets);
}

/// The engine is the same whether it runs here or over SSH, so the remote
/// runtime accepts and refuses exactly what the local one does.
#[test]
fn a_remote_apple_container_target_validates_like_the_local_one() {
    let parse = |kind: &str, extra: &str| -> Result<TargetTemplate> {
        Ok(toml::from_str(&format!(
            r#"kind = "{kind}"
host = "mac.example.com"
image = "example.invalid/agent:latest"
{extra}"#
        ))?)
    };
    for (kind, id) in [
        ("ssh-apple-container", "mac-apple"),
        ("apple-container", "apple"),
    ] {
        let target = parse(kind, "").unwrap();
        target.validate(id).unwrap();
        assert!(target.container().is_some(), "{kind}");
        // Apple's runtime keeps its workspace inside its VM disk image, so
        // Podman's workspace-storage override is refused on both.
        let error = parse(kind, "workspace_storage = { kind = \"container-layer\" }")
            .unwrap()
            .validate(id)
            .unwrap_err();
        assert!(
            format!("{error:#}").contains("only supported by Podman"),
            "{kind}: {error:#}"
        );
        // Both accept `platform`, which only reaches the engine as
        // `--platform`.
        parse(kind, "platform = \"linux/arm64\"")
            .unwrap()
            .validate(id)
            .unwrap_or_else(|error| panic!("{kind}: {error:#}"));
    }
}

#[test]
fn the_current_version_refuses_the_old_fused_kinds() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    // Version 11 is the last one that may still name a fused kind, because
    // that version belongs to the key-binding change rather than this split.
    fs::write(
        &path,
        "version = 11\n[targets.podman]\nkind = \"local-podman\"\nimage = \"a:1\"\n",
    )
    .unwrap();
    assert!(matches!(
        Config::load_from(&path).unwrap().targets["podman"],
        TargetTemplate::LocalPodman { .. }
    ));

    fs::write(
        &path,
        format!(
            "version = {CONFIG_VERSION}\n[targets.podman]\nkind = \"local-podman\"\nimage = \"a:1\"\n"
        ),
    )
    .unwrap();
    let error = format!("{:#}", Config::load_from(&path).unwrap_err());
    assert!(error.contains("\"podman\""), "{error}");
    assert!(error.contains("local-podman"), "{error}");
    assert!(error.contains("machine"), "{error}");
}

/// A single `build.rs` run compiles one channel, so the rule both channels
/// follow is checked directly here, and the baked value is checked against it.
#[test]
fn the_baked_release_image_agrees_with_the_channel_rule() {
    let release = env!("MJ_DAEMON_IMAGE_RELEASE") == "1";
    assert_eq!(
        RELEASE_CONTAINER_IMAGE,
        container_image_for(env!("CARGO_PKG_VERSION"), release)
    );
}

#[test]
fn a_release_pins_its_version_and_a_development_build_uses_latest() {
    let version = env!("CARGO_PKG_VERSION");
    assert_eq!(
        container_image_for(version, true),
        format!("{CONTAINER_IMAGE_REPOSITORY}:{version}")
    );
    assert_eq!(
        container_image_for(version, false),
        "ghcr.io/brokkai/mjolnir/daemon:latest"
    );
}

#[test]
fn legacy_profile_subagents_load_without_migration_and_disappear_on_save() {
    let root = tempfile::tempdir().unwrap();
    let path = root.path().join("config.toml");
    std::fs::write(&path, format!("version = {CONFIG_VERSION}\n[profiles.legacy]\nkind = \"codex\"\nhome = {:?}\nsubagents = {{ mode = \"single_model\", model = \"old\", effort = \"adaptive\" }}\n", root.path().to_string_lossy())).unwrap();
    let config = Config::load_from(&path).unwrap();
    assert!(!config.subagents.is_configured());
    config.save_to(&path).unwrap();
    assert!(
        !std::fs::read_to_string(&path)
            .unwrap()
            .contains("subagents")
    );
    let mut value = serde_json::to_value(&config).unwrap();
    value["subagents"] = serde_json::json!({"straightforward":{"model":"chosen","effort":"adaptive"}, "subtle":{"model":"chosen"}});
    let invalid: Config = serde_json::from_value(value).unwrap();
    assert!(
        invalid
            .validate()
            .unwrap_err()
            .to_string()
            .contains("adaptive")
    );
}

#[test]
fn subtle_subagents_are_optional_but_never_configured_alone() {
    use crate::subagent::SubagentPolicy;
    let choice = |model: &str| SubagentChoice {
        model: model.into(),
        effort: None,
    };
    let mut config = Config::default();
    config.subagents.straightforward = vec![choice("plain")];
    config.validate().unwrap();
    assert!(config.subagents.is_configured());
    let policy = SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    };
    assert!(!config.subagents.offers_subtle(&policy));
    // A session override can add the subtle type for one session.
    let with_subtle = SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: Some(Box::new(choice("smart"))),
    };
    assert!(config.subagents.offers_subtle(&with_subtle));
    config.subagents.subtle = vec![choice("smart")];
    config.validate().unwrap();
    assert!(config.subagents.offers_subtle(&policy));

    config.subagents.straightforward.clear();
    assert!(!config.subagents.is_configured());
    let error = config.validate().unwrap_err().to_string();
    assert!(
        error.contains("[subagents.subtle] requires [subagents.straightforward]"),
        "{error}"
    );
}

#[test]
fn subagent_config_accepts_singular_and_array_and_drops_legacy_yolo() {
    let root = tempfile::tempdir().unwrap();
    let path = root.path().join("config.toml");
    fs::write(
        &path,
        r#"
version = 23

[subagents]
use_same_on_all_targets = false
max_concurrent = 8

[subagents.straightforward]
model = "gpt-5.4-mini"
effort = "high"

[[subagents.primary]]
model = "claude-opus-4-6"
effort = "high"

[[subagents.primary]]
model = "gpt-5.4"
effort = "xhigh"

[subagents.yolo.straightforward]
model = "kimi-k2.5"
"#,
    )
    .unwrap();
    let loaded = Config::load_from(&path).unwrap();
    assert_eq!(loaded.subagents.max_concurrent, 8);
    assert_eq!(loaded.subagents.straightforward.len(), 1);
    assert_eq!(loaded.subagents.straightforward[0].model, "gpt-5.4-mini");
    assert_eq!(loaded.subagents.primary.len(), 2);
    assert!(loaded.subagents.primary_configured());
    assert!(loaded.subagents.is_configured());
    loaded.save_to(&path).unwrap();
    let saved = fs::read_to_string(&path).unwrap();
    assert!(!saved.contains("yolo"), "{saved}");
    assert!(!saved.contains("use_same_on_all_targets"), "{saved}");
    assert!(
        saved.contains(&format!("version = {CONFIG_VERSION}")),
        "{saved}"
    );
}

#[test]
fn subagent_config_rejects_same_provider_in_one_category() {
    let mut config = Config::default();
    config.subagents.primary = vec![
        SubagentChoice {
            model: "claude-opus-4-6".into(),
            effort: Some("high".into()),
        },
        SubagentChoice {
            model: "claude-sonnet-4-6".into(),
            effort: Some("high".into()),
        },
    ];
    let error = config.validate().unwrap_err().to_string();
    assert!(
        error.contains("[subagents.primary] may configure at most one model per provider")
            && error.contains("Anthropic"),
        "{error}"
    );
}

#[test]
fn oracle_configuration_is_independent_and_rejects_adaptive_effort() {
    let mut config = Config::default();
    config.subagents.oracle = vec![SubagentChoice {
        model: "advisor".into(),
        effort: Some("high".into()),
    }];
    config.validate().unwrap();
    assert!(config.subagents.oracle_configured());
    let encoded = serde_json::to_value(&config).unwrap();
    assert_eq!(encoded["subagents"]["oracle"][0]["model"], "advisor");
    let decoded: Config = serde_json::from_value(encoded).unwrap();
    assert_eq!(decoded.subagents.oracle, config.subagents.oracle);
    config.subagents.oracle[0].effort = Some("adaptive".into());
    assert!(
        config
            .validate()
            .unwrap_err()
            .to_string()
            .contains("[subagents.oracle]")
    );
}

/// Codex profiles can point at different providers, so a native Codex thread
/// continues only on a profile that sends requests to the same service. Each
/// profile's provider comes from its own Codex files, overlay included, and a
/// source profile that is gone leaves no evidence of its service.
#[test]
fn native_continuity_follows_the_codex_model_service_not_only_the_harness() {
    let openai = tempfile::tempdir().expect("temporary home");
    let deepseek = tempfile::tempdir().expect("temporary home");
    fs::write(
        deepseek.path().join("config.toml"),
        "model = \"deepseek-v4-pro\"\n\
         model_provider = \"deepseek\"\n\
         [model_providers.deepseek]\n\
         base_url = \"https://api.deepseek.com/v1\"\n\
         env_key = \"DEEPSEEK_API_KEY\"\n\
         wire_api = \"responses\"\n",
    )
    .expect("write Codex configuration");
    fs::write(
        deepseek.path().join("c245.config.toml"),
        "model_reasoning_effort = \"max\"\n",
    )
    .expect("write Codex overlay");
    // The same service under another table name and spelling.
    let renamed = tempfile::tempdir().expect("temporary home");
    fs::write(
        renamed.path().join("config.toml"),
        "model_provider = \"ds\"\n\
         [model_providers.ds]\n\
         base_url = \"https://API.DeepSeek.com/v1/\"\n\
         env_key = \"DEEPSEEK_API_KEY\"\n\
         wire_api = \"responses\"\n",
    )
    .expect("write Codex configuration");
    let profile = |kind: HarnessKind, home: &Path, codex_profile: Option<&str>| HarnessProfile {
        enabled: true,
        environment: Default::default(),
        context_window_bytes: None,
        models: Default::default(),
        legacy_subagents: Default::default(),
        guardian_review_model: None,
        legacy_muse_auto_review: None,
        load_balancing_may_consume_credits: false,
        claude_permission_mode: None,
        mjolnir_guardian: true,
        aws: None,
        codex_profile: codex_profile.map(str::to_owned),
        ..HarnessProfile::new(kind, home.to_path_buf())
    };
    let mut config = Config::default();
    for (id, profile) in [
        ("codex3", profile(HarnessKind::Codex, openai.path(), None)),
        ("codex4", profile(HarnessKind::Codex, openai.path(), None)),
        (
            "deepseek245",
            profile(HarnessKind::Codex, deepseek.path(), Some("c245")),
        ),
        ("ds", profile(HarnessKind::Codex, renamed.path(), None)),
        ("claude1", profile(HarnessKind::Claude, openai.path(), None)),
        ("claude2", profile(HarnessKind::Claude, openai.path(), None)),
    ] {
        config.profiles.insert(id.into(), profile);
    }
    let continues = |kind, source: &str, destination: &str| {
        config
            .native_continuity(kind, source, destination)
            .unwrap_or_else(|error| panic!("{source} -> {destination}: {error:#}"))
    };

    assert!(continues(HarnessKind::Codex, "codex3", "codex4"));
    assert!(!continues(HarnessKind::Codex, "codex3", "deepseek245"));
    assert!(!continues(HarnessKind::Codex, "deepseek245", "codex3"));
    assert!(continues(HarnessKind::Codex, "deepseek245", "ds"));
    assert!(!continues(HarnessKind::Codex, "codex3", "claude1"));
    assert!(continues(HarnessKind::Claude, "claude1", "claude2"));
    // "Unknown" is not "the same": a removed Codex profile could have named
    // any provider, while every Claude profile uses Claude's own service.
    assert!(!continues(HarnessKind::Codex, "removed", "codex4"));
    assert!(continues(HarnessKind::Claude, "removed", "claude2"));
}

/// The removed `trigger` and `enabled` keys load with any value. A table that
/// names no reviewers keeps asking for automatic ones only if it asked for
/// review, and the key is written only while that is still pending.
#[test]
fn removed_review_keys_load_and_only_pending_automatic_reviewers_keep_the_trigger() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    for (settings, expected, pending) in [
        ("", ReviewTrigger::Off, false),
        ("enabled = true", ReviewTrigger::Push, true),
        ("enabled = false", ReviewTrigger::Off, false),
        (
            "enabled = true\ntrigger = \"off\"",
            ReviewTrigger::Off,
            false,
        ),
        (
            "enabled = false\ntrigger = \"turn\"",
            ReviewTrigger::Push,
            true,
        ),
        (
            "enabled = true\ntrigger = \"push\"",
            ReviewTrigger::Push,
            true,
        ),
        ("trigger = \"sometimes\"", ReviewTrigger::Off, false),
        ("trigger = 7", ReviewTrigger::Off, false),
    ] {
        fs::write(
            &path,
            format!("version = {CONFIG_VERSION}\n[profiles.reviewer]\nkind = \"claude\"\nhome = \"/profiles/reviewer\"\n[review]\nprofile = \"reviewer\"\n{settings}\n"),
        )
        .unwrap();
        let config = Config::load_from(&path).unwrap();
        assert_eq!(config.review.trigger(), expected, "{settings}");
        assert_eq!(config.review.is_legacy(), pending, "{settings}");
        config.save_to(&path).unwrap();
        let saved: toml::Value = toml::from_str(&fs::read_to_string(&path).unwrap()).unwrap();
        let review = saved.get("review");
        assert!(review.is_none_or(|review| review.get("enabled").is_none()));
        assert_eq!(
            review.and_then(|review| review.get("trigger")?.as_str()),
            pending.then_some("push"),
            "{settings}"
        );
    }
}

/// Review is on exactly when reviewers are configured, whatever the removed
/// `trigger` key said, and the next save drops the key.
#[test]
fn review_is_on_exactly_when_reviewers_are_configured_and_the_trigger_is_dropped() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("config.toml");
    let reviewers = "reviewers = [{ model = \"gpt-6-terra\" }]";
    for trigger in [None, Some("off"), Some("push"), Some("turn")] {
        for (list, expected) in [
            (reviewers, ReviewTrigger::Push),
            ("reviewers = []", ReviewTrigger::Off),
        ] {
            let line = trigger.map_or(String::new(), |trigger| {
                format!("trigger = \"{trigger}\"\n")
            });
            fs::write(
                &path,
                format!("version = {CONFIG_VERSION}\n# kept\n[review]\n{line}{list}\n"),
            )
            .unwrap();
            let mut config = Config::load_from(&path).unwrap();
            assert_eq!(config.review.trigger(), expected, "{trigger:?} {list}");
            config.phone.enabled = false;
            config.save_to(&path).unwrap();
            let saved = fs::read_to_string(&path).unwrap();
            assert!(!saved.contains("trigger"), "{saved}");
            assert!(saved.contains("# kept"), "{saved}");
            let reloaded = Config::load_from(&path).unwrap();
            assert_eq!(reloaded.review.trigger(), expected, "{saved}");
        }
    }
    // Once automatic reviewers are chosen the pending trigger goes too.
    let mut pending = ReviewConfig::legacy_default();
    assert_eq!(pending.trigger(), ReviewTrigger::Push);
    pending.reviewers = vec![SubagentChoice {
        model: "gpt-6-terra".into(),
        effort: None,
    }];
    pending.clear_legacy();
    assert!(!toml::to_string(&pending).unwrap().contains("trigger"));
}

/// A session that chose Off is off whatever reviewers exist; one that names
/// neither Off nor Push follows whether review is on.
#[test]
fn session_choice_decides_whether_review_runs() {
    let choice = SubagentChoice {
        model: "gpt-6-terra".into(),
        effort: None,
    };
    let on = ReviewConfig {
        reviewers: vec![choice.clone()],
        ..ReviewConfig::default()
    };
    let off = ReviewConfig::default();
    let inherit = SessionReview::Inherit {
        reviewers: Some(vec![choice.clone()]),
    };
    let push = SessionReview::Push { reviewers: None };
    assert_eq!(
        on.for_session(Some(&SessionReview::Off)).trigger(),
        ReviewTrigger::Off
    );
    assert_eq!(on.for_session(Some(&push)).trigger(), ReviewTrigger::Push);
    assert_eq!(
        on.for_session(Some(&inherit)).trigger(),
        ReviewTrigger::Push
    );
    // A session reviewer choice enables review even without global reviewers.
    assert_eq!(
        off.for_session(Some(&inherit)).trigger(),
        ReviewTrigger::Push
    );
    assert_eq!(
        off.for_session(Some(&SessionReview::Push {
            reviewers: Some(vec![choice])
        }))
        .trigger(),
        ReviewTrigger::Push
    );
    assert_eq!(off.for_session(Some(&push)).trigger(), ReviewTrigger::Off);
}

/// Per-turn review was removed. Sessions and launch files an older build
/// stored with `turn` (or `on`) read as `push`, and are written as `push`.
#[test]
fn stored_turn_review_reads_as_push_and_is_never_written() {
    let choice = r#"[{"model":"gpt-6-terra","effort":"high"}]"#;
    for mode in ["turn", "on", "push"] {
        let session: SessionReview =
            serde_json::from_str(&format!(r#"{{"mode":"{mode}","reviewers":{choice}}}"#)).unwrap();
        assert!(matches!(
            &session,
            SessionReview::Push { reviewers: Some(reviewers) } if reviewers.len() == 1
        ));
        assert_eq!(session.trigger(), Some(ReviewTrigger::Push));
        let saved = serde_json::to_value(&session).unwrap();
        assert_eq!(saved["mode"], "push");
    }
    // The count, model and effort form an older build stored.
    let legacy: SessionReview =
        serde_json::from_str(r#"{"mode":"turn","count":2,"model":"gpt-6-terra"}"#).unwrap();
    assert_eq!(legacy.trigger(), Some(ReviewTrigger::Push));
    assert_eq!(serde_json::to_value(&legacy).unwrap()["mode"], "push");
    let trigger: ReviewTrigger = serde_json::from_str(r#""turn""#).unwrap();
    assert_eq!(trigger, ReviewTrigger::Push);
    assert_eq!(serde_json::to_string(&trigger).unwrap(), r#""push""#);
}

// Hard-won: 060306642: startup discovery duplicated a home containing `..`.
#[test]
fn setup_additions_recognizes_equivalent_profile_homes() {
    let directory = tempfile::tempdir().unwrap();
    let root = fs::canonicalize(directory.path()).unwrap();
    let home = root.join("home/.claude");
    fs::create_dir_all(&home).unwrap();
    fs::create_dir(root.join("profiles")).unwrap();
    let mut spellings = vec![root.join("profiles/../home/./.claude")];
    #[cfg(unix)]
    {
        fs::create_dir(root.join("redirect")).unwrap();
        let link = root.join("redirect/linked-home");
        std::os::unix::fs::symlink(root.join("home"), &link).unwrap();
        spellings.push(link.join(".claude"));
        // Resolve symlinks before `..`: lexical collapse would choose the wrong folder.
        spellings.push(link.join("../home/.claude"));
    }
    // Missing intermediate directories and homes exercise the lexical fallback.
    spellings.push(root.join("missing/../home/.claude"));
    let absent = root.join("absent/.claude");
    let home_expansion = crate::path_input::user_home().map(|user_home| {
        let relative =
            PathBuf::from(directory.path().file_name().unwrap()).join("missing/../.claude");
        (Path::new("~").join(&relative), user_home.join(relative))
    });
    for (configured_home, detected_home) in spellings
        .into_iter()
        .map(|configured| (configured, home.clone()))
        .chain([(root.join("missing/../absent/./.claude"), absent)])
        .chain(home_expansion)
    {
        let profile = |home: PathBuf| HarnessProfile {
            enabled: true,
            environment: Default::default(),
            context_window_bytes: None,
            models: Default::default(),
            legacy_subagents: Default::default(),
            guardian_review_model: None,
            legacy_muse_auto_review: None,
            load_balancing_may_consume_credits: false,
            claude_permission_mode: None,
            mjolnir_guardian: true,
            aws: None,
            codex_profile: None,
            ..HarnessProfile::new(HarnessKind::Claude, home)
        };
        let mut configured = Config::default();
        configured
            .profiles
            .insert("claude".into(), profile(configured_home.clone()));
        let mut discovered = Config::default();
        discovered
            .profiles
            .insert("claude".into(), profile(detected_home));
        discovered
            .profiles
            .insert("different".into(), profile(root.join("different/.claude")));
        let additions = configured.setup_additions(&discovered);
        assert_eq!(
            additions.profiles.keys().collect::<Vec<_>>(),
            ["different"],
            "{}",
            configured_home.display()
        );
        assert_eq!(configured.profiles["claude"].home, configured_home);
    }
}

/// `models` is optional: a profile without it loads unchanged and saves
/// without the key, and a list survives a save and reload.
#[test]
fn a_profile_models_allow_list_round_trips_and_is_omitted_when_empty() {
    let directory = tempfile::tempdir().unwrap();
    let home = directory.path().join("opencode");
    fs::create_dir(&home).unwrap();
    let path = directory.path().join("config.toml");
    fs::write(
        &path,
        format!(
            "version = {CONFIG_VERSION}\n[profiles.ds8bit]\nkind = \"open-code\"\nhome = {:?}\n",
            home.display().to_string()
        ),
    )
    .unwrap();

    let mut config = Config::load_from(&path).unwrap();
    assert!(config.profiles["ds8bit"].models.is_empty());
    config.save_to(&path).unwrap();
    assert!(!fs::read_to_string(&path).unwrap().contains("models"));
    // The credits option loads off, is not written while off, and survives
    // being on.
    assert!(!config.profiles["ds8bit"].load_balancing_may_consume_credits);
    assert!(
        !fs::read_to_string(&path)
            .unwrap()
            .contains("load_balancing_may_consume_credits")
    );
    config
        .profiles
        .get_mut("ds8bit")
        .unwrap()
        .load_balancing_may_consume_credits = true;
    config.save_to(&path).unwrap();
    assert!(
        Config::load_from(&path).unwrap().profiles["ds8bit"].load_balancing_may_consume_credits
    );
    config
        .profiles
        .get_mut("ds8bit")
        .unwrap()
        .load_balancing_may_consume_credits = false;
    config.save_to(&path).unwrap();

    let listed = "openrouter/deepseek/deepseek-v4.1-flash-1017".to_owned();
    config.profiles.get_mut("ds8bit").unwrap().models = vec![listed.clone()];
    config.save_to(&path).unwrap();
    assert!(fs::read_to_string(&path).unwrap().contains(&listed));
    assert_eq!(
        Config::load_from(&path).unwrap().profiles["ds8bit"].models,
        [listed]
    );
}

#[test]
fn an_aws_role_table_on_a_profile_that_cannot_use_it_does_not_refuse_sessions() {
    let home = tempfile::tempdir().unwrap();
    let mut profile = HarnessProfile::new(HarnessKind::Claude, home.path());
    profile.aws = Some(AwsRoleConfig {
        role_arn: "arn:aws:iam::123456789012:role/mj-bedrock".into(),
        session_policy: None,
        session_policy_arns: Vec::new(),
        duration_seconds: None,
        source_identity: false,
    });
    assert_ne!(profile.auth_scheme(), AuthScheme::AwsCredentialChain);
    profile.ensure_ready("claude").unwrap();
}

/// Real harness configuration must attribute the quota source, even when
/// model requests or the local provider table name point somewhere else.
// Hard-won: quota pooling attributed Anthropic OAuth allowance to endpoint overrides.
#[test]
fn quota_provider_reads_harness_configuration() {
    let home = tempfile::tempdir().expect("profile home");
    std::fs::write(
        home.path().join("config.toml"),
        "model_provider = 'openai'\n",
    )
    .unwrap();
    std::fs::write(home.path().join("deep.config.toml"), "model_provider = 'openai-compatible'\n[model_providers.openai-compatible]\nname = 'Proxy'\nbase_url = 'https://api.deepseek.com/v1'\nwire_api = 'responses'\nenv_key = 'DEEPSEEK_API_KEY'\n").unwrap();
    let mut profile = HarnessProfile::new(HarnessKind::Codex, home.path());
    profile.codex_profile = Some("deep".into());
    assert_eq!(profile.quota_provider(), QuotaProvider::DeepSeek);
    profile.codex_profile = None;
    assert_eq!(profile.quota_provider(), QuotaProvider::OpenAI);
    profile.environment.insert(
        "OPENAI_BASE_URL".into(),
        "https://api.deepseek.com/v1".into(),
    );
    std::fs::write(
        home.path().join("auth.json"),
        r#"{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{"access_token":"a"}}"#,
    )
    .unwrap();
    assert_eq!(profile.quota_provider(), QuotaProvider::OpenAI);
    std::fs::write(
        home.path().join("auth.json"),
        r#"{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test"}"#,
    )
    .unwrap();
    // Collection still asks the ChatGPT login for its allowance, even though
    // API-key model requests can follow OPENAI_BASE_URL to DeepSeek.
    assert_eq!(
        CodexQuotaSource::of_profile(&profile),
        CodexQuotaSource::ChatGptLogin
    );
    assert_eq!(profile.quota_provider(), QuotaProvider::OpenAI);

    // Custom table names cannot split one service's quota or impersonate another.
    for (id, endpoint) in [
        ("anthropic", "https://api.z.ai/api/coding/paas/v4"),
        ("another-table", "https://open.bigmodel.cn/api/paas/v4"),
    ] {
        std::fs::write(
            home.path().join("config.toml"),
            format!(
                "model_provider = '{id}'\n[model_providers.{id}]\nbase_url = '{endpoint}'\nwire_api = 'responses'\nenv_key = 'ZAI_API_KEY'\n"
            ),
        )
        .unwrap();
        assert_eq!(profile.quota_provider(), QuotaProvider::Zai);
    }

    std::fs::write(
        home.path().join("opencode.jsonc"),
        r#"{
        // OpenCode allows comments and trailing commas.
        "model": "local-table/some-model",
        "provider": {"local-table": {"options": {"baseURL": "https://api.moonshot.ai/v1"}}},
    }"#,
    )
    .unwrap();
    let profile = HarnessProfile::new(HarnessKind::OpenCode, home.path());
    assert_eq!(profile.quota_provider(), QuotaProvider::Moonshot);

    std::fs::write(
        home.path().join(".credentials.json"),
        r#"{"claudeAiOauth":{"accessToken":"test-oauth","refreshToken":"test-refresh","expiresAt":4102444800000,"subscriptionType":"max"}}"#,
    )
    .unwrap();
    let mut profile = HarnessProfile::new(HarnessKind::Claude, home.path());
    profile.environment.insert(
        "ANTHROPIC_BASE_URL".into(),
        "https://api.deepseek.com/anthropic".into(),
    );
    assert_eq!(profile.quota_provider(), QuotaProvider::Anthropic);
    // Claude quota comes from the same OAuth login even through a model proxy.
    profile.environment.insert(
        "ANTHROPIC_BASE_URL".into(),
        "https://openrouter.ai/api".into(),
    );
    assert_eq!(profile.quota_provider(), QuotaProvider::Anthropic);
    profile
        .environment
        .insert("CLAUDE_CODE_USE_BEDROCK".into(), "1".into());
    assert_eq!(profile.auth_scheme(), AuthScheme::AwsCredentialChain);
    assert_eq!(profile.quota_provider(), QuotaProvider::Anthropic);

    let mut profile = HarnessProfile::new(HarnessKind::Muse, home.path());
    profile
        .environment
        .insert("TBH_MINT_BASE_URL".into(), "https://api.meta.ai".into());
    profile
        .environment
        .insert("TBH_AUTH_BASE_URL".into(), "https://auth.meta.com".into());
    assert_eq!(profile.quota_provider(), QuotaProvider::Meta);
    assert_eq!(profile.quota_provider().display_name(), "Meta");
    // Only the mint endpoint supplies quota; the OAuth endpoint renews tokens.
    profile.environment.insert(
        "TBH_AUTH_BASE_URL".into(),
        "https://login.example.test".into(),
    );
    assert_eq!(profile.quota_provider(), QuotaProvider::Meta);
    profile.environment.insert(
        "TBH_MINT_BASE_URL".into(),
        "https://mint.example.test".into(),
    );
    assert_eq!(
        profile.quota_provider(),
        QuotaProvider::Other("mint.example.test".into())
    );

    // Meta deployments group together across harnesses and local table names.
    let profile = HarnessProfile::new(HarnessKind::OpenCode, home.path());
    for endpoint in [
        "https://api.meta.ai/v1",
        "https://auth.meta.com/oidc/device/token/",
        "https://openrouter.ai/api",
    ] {
        std::fs::write(
            home.path().join("opencode.jsonc"),
            serde_json::json!({
                "model": "local-table/some-model",
                "provider": {"local-table": {"options": {"baseURL": endpoint}}},
            })
            .to_string(),
        )
        .unwrap();
        let expected = if endpoint.contains("openrouter") {
            QuotaProvider::Other("openrouter.ai".into())
        } else {
            QuotaProvider::Meta
        };
        assert_eq!(profile.quota_provider(), expected);
    }
}

#[test]
fn mcp_servers_upgrade_from_version_24_and_round_trip_references() {
    let text = r#"version = 24

[mcp.servers.context7]
command = "npx"
args = ["-y", "@upstash/context7-mcp"]
env = { CONTEXT7_KEY = { from_secret = "MCP_TEST_KEY" } }
"#;
    let config: Config = toml::from_str(text).unwrap();
    assert_eq!(config.version, CONFIG_VERSION);
    assert_eq!(
        config.mcp.servers["context7"].args,
        ["-y", "@upstash/context7-mcp"]
    );
    assert_eq!(
        config.mcp.servers["context7"].env.sources()["CONTEXT7_KEY"],
        EnvironmentValue::FromSecret("MCP_TEST_KEY".into())
    );

    // A save writes the current version and keeps the reference, not the
    // secret it resolved to.
    let saved = toml::to_string(&config).unwrap();
    assert!(saved.contains("from_secret = \"MCP_TEST_KEY\""), "{saved}");
    let reparsed: Config = toml::from_str(&saved).unwrap();
    assert_eq!(reparsed.mcp, config.mcp);

    let mut reserved = Config::default();
    reserved.mcp.servers.insert(
        "mj-agents".into(),
        McpServerConfig {
            command: "server".into(),
            ..McpServerConfig::default()
        },
    );
    let error = reserved.validate().unwrap_err().to_string();
    assert!(error.contains("reserved by Mjolnir"), "{error}");
}

#[test]
fn container_gpu_and_shm_parsing() {
    assert_eq!(parse_container_gpus(" ALL ").unwrap(), ContainerGpus::All);
    assert_eq!(
        parse_container_gpus("0, GPU-abc,0:0").unwrap(),
        ContainerGpus::Devices(vec!["0".into(), "GPU-abc".into(), "0:0".into()])
    );
    for invalid in [
        "", ",", "0,", "all,0", "0,0", "-1", ".", "..", "0 1", "x/y", "x=y", "\"0\"",
    ] {
        assert!(parse_container_gpus(invalid).is_err(), "{invalid}");
    }
    assert_eq!(container_shm_size("16g").unwrap(), 16_i64 << 30);
    for invalid in ["0", "invalid", "999999999999999999999999g"] {
        assert!(container_shm_size(invalid).is_err(), "{invalid}");
    }
}

#[test]
fn container_gpu_and_shm_target_validation_and_retention() {
    let container: ContainerTemplate =
        serde_json::from_value(serde_json::json!({"image":"test", "gpus":"0,2", "shm_size":"16g"}))
            .unwrap();
    for target in [
        TargetTemplate::LocalPodman {
            container: container.clone(),
        },
        TargetTemplate::LocalDocker {
            container: container.clone(),
        },
    ] {
        target.validate("gpu").unwrap();
        let retained = target.without_launch_only_settings();
        assert_eq!(retained.container().unwrap().gpus.as_deref(), Some("0,2"));
        assert_eq!(
            retained.container().unwrap().shm_size.as_deref(),
            Some("16g")
        );
    }
    let ssh = SshConnection {
        host: "example".into(),
        user: None,
        identity_file: None,
        extra_args: vec![],
    };
    for target in [
        TargetTemplate::AppleContainer {
            container: container.clone(),
        },
        TargetTemplate::SshAppleContainer {
            ssh: ssh.clone(),
            container: container.clone(),
        },
        TargetTemplate::SshNitro { ssh, container },
    ] {
        assert!(target.validate("gpu").is_err());
    }
}
