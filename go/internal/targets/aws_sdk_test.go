package targets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == AWSHelperArg {
		os.Exit(RunAWSHelper(os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func TestAWSHelperUsesSelectedProfileAndAssumesRole(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	credentials := filepath.Join(dir, "credentials")
	if err := os.WriteFile(config, []byte("[profile selected]\nregion = us-east-1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentials, []byte("[selected]\naws_access_key_id = selectedkey\naws_secret_access_key = selectedsecret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", config)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credentials)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "wrongkey")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wrongsecret")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "selectedkey") {
			t.Error("wrong signing identity")
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Form.Get("Action") != "AssumeRole" || r.Form.Get("RoleSessionName") != "mj-test" || r.Form.Get("SourceIdentity") != "mj-test" || r.Form.Get("Policy") == "" {
			t.Errorf("bad request: %v", r.Form)
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult><Credentials><AccessKeyId>rolekey</AccessKeyId><SecretAccessKey>rolesecret</SecretAccessKey><SessionToken>token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`)
	}))
	defer server.Close()
	t.Setenv("AWS_ENDPOINT_URL_STS", server.URL)
	profile := "selected"
	cfg, err := LoadAWSConfig(context.Background(), &profile, "eu-west-1")
	if err != nil || cfg.Region != "eu-west-1" {
		t.Fatalf("region %q: %v", cfg.Region, err)
	}
	client, ok := cfg.HTTPClient.(*awshttp.BuildableClient)
	if !ok {
		t.Fatalf("expected SDK transport, got %T", cfg.HTTPClient)
	}
	if timeout, set := client.GetReadTimeout(); !set || timeout != time.Minute {
		t.Fatalf("SDK socket read timeout = %s, set = %t", timeout, set)
	}
	role := assumeRoleTestRole()
	role.SourceIdentity = true
	request, _ := json.Marshal(awsHelperRequest{Profile: &profile, Role: &role, SessionName: "mj-test"})
	var out, stderr bytes.Buffer
	if code := RunAWSHelper(bytes.NewReader(request), &out, &stderr); code != 0 {
		t.Fatalf("helper %d: %s", code, stderr.String())
	}
	result, err := core.AwsCredentialsFromAssumeRole(profile, out.Bytes())
	encoded, _ := result.Encode()
	if err != nil || !strings.Contains(string(encoded), "rolekey") {
		t.Fatalf("bad result: %v", err)
	}
}

func TestAWSHelperCancellationAndDiagnosticRedaction(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  error
	}{
		{"operation cancelled", core.ErrOperationCancelled, core.ErrOperationCancelled},
		{"context cancelled", context.Canceled, context.Canceled},
		{"deadline", context.DeadlineExceeded, context.DeadlineExceeded},
		{"other failure", errors.New("failed"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := awsCredentialsExecutor{executeInput: func(*core.CommandSpec, io.Reader) (core.CommandOutput, error) {
				return core.CommandOutput{}, fmt.Errorf("private-secret: %w", tc.cause)
			}}
			role := assumeRoleTestRole()
			scoped := assumeRoleTestSource(role)
			unscoped := scoped
			unscoped.Role = nil
			checks := []struct {
				name string
				run  func() error
			}{
				{"export", func() error { _, err := Export(&unscoped, executor); return err }},
				{"scoped cache", func() error {
					_, err := awsCredentialCacheWithClock(time.Now).CredentialsFor(assumeRoleSession, &scoped, executor, 0)
					return err
				}},
				{"role probe", func() error { _, err := Probe(&scoped, executor); return err }},
				{"identity probe", func() error { return ProbeAWSIdentity(&core.HarnessProfile{}, core.ThisMachineOS(), executor) }},
			}
			for _, check := range checks {
				t.Run(check.name, func(t *testing.T) {
					err := check.run()
					if err == nil {
						t.Fatal("expected failure")
					}
					if tc.want != nil && !errors.Is(err, tc.want) {
						t.Fatalf("got %v, want cancellation %v", err, tc.want)
					}
					if tc.want == nil && (errors.Is(err, core.ErrOperationCancelled) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
						t.Fatalf("unexpected cancellation: %v", err)
					}
					if strings.Contains(err.Error(), "private-secret") {
						t.Fatalf("leaked helper error: %v", err)
					}
				})
			}
		})
	}
}

func TestAWSProfileMFAReportsActionableGuidance(t *testing.T) {
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config")
	credentialsFile := filepath.Join(dir, "credentials")
	configText := "[profile mfa]\nrole_arn = arn:aws:iam::123456789012:role/example\nsource_profile = source\nmfa_serial = arn:aws:iam::123456789012:mfa/private-serial\n"
	if err := os.WriteFile(configFile, []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentialsFile, []byte("[source]\naws_access_key_id = key\naws_secret_access_key = secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"AWS_CONFIG_FILE": configFile, "AWS_SHARED_CREDENTIALS_FILE": credentialsFile, "AWS_PROFILE": "mfa", "AWS_EC2_METADATA_DISABLED": "true", "AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": ""} {
		t.Setenv(k, v)
	}
	profile := "mfa"
	_, err := LoadAWSConfig(context.Background(), &profile, "")
	if !errors.Is(err, ErrAWSProfileMFA) {
		t.Fatalf("LoadAWSConfig: %v", err)
	}
	env := map[string]string{"AWS_CONFIG_FILE": configFile, "AWS_SHARED_CREDENTIALS_FILE": credentialsFile, "AWS_PROFILE": profile, "AWS_EC2_METADATA_DISABLED": "true"}
	role := assumeRoleTestRole()
	source := core.AwsCredentialSource{Environment: env, Role: &role}
	unscoped := source
	unscoped.Role = nil
	checks := []struct {
		name string
		run  func() error
	}{
		{"export", func() error { _, err := Export(&unscoped, isolatedAws); return err }},
		{"scoped", func() error {
			_, err := awsCredentialCacheWithClock(time.Now).CredentialsFor(assumeRoleSession, &source, isolatedAws, 0)
			return err
		}},
		{"role probe", func() error { _, err := Probe(&source, isolatedAws); return err }},
		{"identity probe", func() error {
			return ProbeAWSIdentity(&core.HarnessProfile{Environment: core.EnvironmentFromMap(env)}, core.ThisMachineOS(), isolatedAws)
		}},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			err := check.run()
			if !errors.Is(err, ErrAWSProfileMFA) {
				t.Fatalf("got %v", err)
			}
			for _, want := range []string{"cannot prompt", "AWS CLI role cache", "IAM Identity Center", "credential_process"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q: %v", want, err)
				}
			}
			for _, secret := range []string{"private-serial", "trust policy", "secret"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("unexpected %q: %v", secret, err)
				}
			}
		})
	}
}

func TestAWSHelperRoleSourceRegion(t *testing.T) {
	for _, tc := range []struct {
		name, configuredRegion, wantRegion string
	}{
		{"regionless", "", "us-east-1"},
		{"profile region", "eu-west-2", "eu-west-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "config")
			credentialsPath := filepath.Join(dir, "credentials")
			profileText := "[profile selected]\nrole_arn = arn:aws:iam::123456789012:role/source\nsource_profile = source\n"
			if tc.configuredRegion != "" {
				profileText += "region = " + tc.configuredRegion + "\n"
			}
			if err := os.WriteFile(configPath, []byte(profileText), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(credentialsPath, []byte("[source]\naws_access_key_id = sourcekey\naws_secret_access_key = sourcesecret\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				auth := r.Header.Get("Authorization")
				if !strings.Contains(auth, "Credential=sourcekey/") || !strings.Contains(auth, "/"+tc.wantRegion+"/sts/aws4_request") {
					t.Errorf("wrong signing scope: %s", auth)
				}
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				if r.Form.Get("Action") != "AssumeRole" || r.Form.Get("RoleArn") != "arn:aws:iam::123456789012:role/source" {
					t.Errorf("unexpected STS request: %v", r.Form)
				}
				w.Header().Set("Content-Type", "text/xml")
				_, _ = io.WriteString(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult><Credentials><AccessKeyId>rolekey</AccessKeyId><SecretAccessKey>rolesecret</SecretAccessKey><SessionToken>token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`)
			}))
			defer server.Close()
			source := core.AwsCredentialSource{Environment: map[string]string{
				"AWS_PROFILE": "selected", "AWS_CONFIG_FILE": configPath, "AWS_SHARED_CREDENTIALS_FILE": credentialsPath,
				"AWS_EC2_METADATA_DISABLED": "true", "AWS_ENDPOINT_URL_STS": server.URL,
			}}
			credentials, err := Export(&source, isolatedAws)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := credentials.Encode()
			if err != nil || !bytes.Contains(encoded, []byte("rolekey")) {
				t.Fatalf("unexpected credentials: %v", err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("STS calls = %d, want 1", got)
			}
		})
	}
}

func TestLoadAWSConfigLeavesRegionUnset(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config")
	credentialsPath := filepath.Join(dir, "credentials")
	if err := os.WriteFile(configPath, []byte("[profile selected]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentialsPath, []byte("[selected]\naws_access_key_id = key\naws_secret_access_key = secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"AWS_CONFIG_FILE": configPath, "AWS_SHARED_CREDENTIALS_FILE": credentialsPath, "AWS_REGION": "", "AWS_DEFAULT_REGION": ""} {
		t.Setenv(key, value)
	}
	profile := "selected"
	cfg, err := LoadAWSConfig(context.Background(), &profile, "")
	if err != nil || cfg.Region != "" {
		t.Fatalf("region = %q, error = %v", cfg.Region, err)
	}
}

// TestAWSCredentialProcessFixture emits deliberately malformed credentials for
// a child test process; the values must never appear in an SDK error.
func TestAWSCredentialProcessFixture(t *testing.T) {
	if marker := os.Getenv("MJ_TEST_MALFORMED_AWS_PROCESS"); marker != "" {
		if os.WriteFile(marker, []byte(strconv.Itoa(os.Getpid())), 0600) != nil {
			os.Exit(1)
		}
		if release := os.Getenv("MJ_TEST_AWS_PROCESS_RELEASE"); release != "" {
			// The wait also ends once the directory or the test is gone.
			owner, err := strconv.ParseUint(os.Getenv("MJ_TEST_AWS_PROCESS_OWNER"), 10, 32)
			if err != nil {
				os.Exit(1)
			}
			for client.ProcessIsAlive(uint32(owner)) {
				if _, err := os.Stat(release); err == nil {
					break
				}
				if _, err := os.Stat(filepath.Dir(release)); err != nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		_, _ = io.WriteString(os.Stderr, "DUMMY_STDERR_23")
		if os.Getenv("MJ_TEST_AWS_PROCESS_SUCCESS") == "1" {
			_, _ = io.WriteString(os.Stdout, `{"Version":1,"AccessKeyId":"sourcekey","SecretAccessKey":"sourcesecret","SessionToken":"token","Expiration":"2099-01-01T00:00:00Z"}`)
		} else {
			_, _ = io.WriteString(os.Stdout, `{"Version":1,"AccessKeyId":"DUMMY_ACCESS_23","SecretAccessKey":"DUMMY_SECRET_23","Extra":"DUMMY_EXTRA_23",}`)
		}
		os.Exit(0)
	}
}

func awsProcessFixtureConfig(t *testing.T) (string, string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := core.PosixQuote(executable) + " -test.run=^TestAWSCredentialProcessFixture$"
	if runtime.GOOS == "windows" {
		// The SDK starts credential_process as exec.Command("cmd.exe", "/C",
		// command), and Go writes each quote inside that argument as \", which
		// cmd.exe does not read, so the program path cannot be quoted. cmd.exe
		// also takes ^ as its escape character. A path that needs quoting
		// cannot be started this way at all.
		if strings.ContainsAny(executable, " \t&<>()@^|%!\"") {
			t.Skipf("cmd.exe cannot start %s without quoting it, which the SDK's command line does not carry", executable)
		}
		command = executable + " -test.run=TestAWSCredentialProcessFixture$"
	}
	dir := t.TempDir()
	configPath, credentialsPath := filepath.Join(dir, "config"), filepath.Join(dir, "credentials")
	data := "[profile process]\ncredential_process = " + command + "\n[profile role]\nrole_arn = arn:aws:iam::123456789012:role/example\nsource_profile = process\n"
	if err := os.WriteFile(configPath, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentialsPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return configPath, credentialsPath
}

// The parent captures this process's stderr as well as the returned SDK error.
func TestAWSCredentialProcessScenario(t *testing.T) {
	profile := os.Getenv("MJ_TEST_AWS_SCENARIO")
	if profile == "" {
		return
	}
	cfg, err := LoadAWSConfig(context.Background(), &profile, "eu-west-2")
	if err != nil {
		t.Fatal(err)
	}
	original := profile
	profile = "changed-after-load"
	if os.Getenv("MJ_TEST_AWS_PROCESS_SUCCESS") == "1" {
		credentials, err := cfg.Credentials.Retrieve(context.Background())
		want := "sourcekey"
		if original == "role" {
			want = "rolekey"
		}
		if err != nil || credentials.AccessKeyID != want {
			t.Fatalf("credentials access key = %q, error = %v", credentials.AccessKeyID, err)
		}
		return
	}
	_, err = sts.NewFromConfig(cfg).GetCallerIdentity(context.Background(), &sts.GetCallerIdentityInput{})
	if err == nil || !strings.Contains(err.Error(), "credential_process") {
		t.Fatalf("expected credential_process failure: %v", err)
	}
	var providerError *processcreds.ProviderError
	if errors.As(err, &providerError) {
		t.Fatal("credential process provider error remains in the error chain")
	}
	for _, secret := range []string{"DUMMY_ACCESS_23", "DUMMY_SECRET_23", "DUMMY_EXTRA_23", "DUMMY_STDERR_23", `"Version"`, `"AccessKeyId"`} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("credential_process output leaked in error: %v", err)
		}
	}
}

func TestAWSCredentialProcessIsolation(t *testing.T) {
	configPath, credentialsPath := awsProcessFixtureConfig(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "/eu-west-2/sts/aws4_request") {
			t.Errorf("wrong STS signing region: %s", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult><Credentials><AccessKeyId>rolekey</AccessKeyId><SecretAccessKey>rolesecret</SecretAccessKey><SessionToken>token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`)
	}))
	defer server.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"process", "role"} {
		for _, success := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/success=%t", profile, success), func(t *testing.T) {
				marker := filepath.Join(t.TempDir(), "ran")
				cmd := core.NewCommandSpec(executable, []string{"-test.run=^TestAWSCredentialProcessScenario$"})
				cmd.ClearEnv = true
				cmd.Env = map[string]string{
					"PATH": os.Getenv("PATH"), "AWS_CONFIG_FILE": configPath, "AWS_SHARED_CREDENTIALS_FILE": credentialsPath,
					"AWS_EC2_METADATA_DISABLED": "true", "AWS_ENDPOINT_URL_STS": server.URL,
					"MJ_TEST_MALFORMED_AWS_PROCESS": marker, "MJ_TEST_AWS_SCENARIO": profile,
				}
				if success {
					cmd.Env["MJ_TEST_AWS_PROCESS_SUCCESS"] = "1"
				}
				// Windows needs SystemRoot to launch cmd.exe for credential_process.
				if runtime.GOOS == "windows" {
					cmd.Env["SystemRoot"] = os.Getenv("SystemRoot")
				}
				out, err := (core.ProcessExecutor{}).Execute(&cmd)
				if err != nil || out.Status != 0 {
					t.Fatalf("scenario failed: %v, status %d, stdout %s, stderr %s", err, out.Status, out.Stdout, out.Stderr)
				}
				if bytes.Contains(out.Stderr, []byte("DUMMY_STDERR_23")) {
					t.Fatal("credential process stderr escaped")
				}
				if _, err := os.Stat(marker); err != nil {
					t.Fatalf("credential process did not run: %v", err)
				}
			})
		}
	}
}

func TestAWSCredentialProcessCancelledWait(t *testing.T) {
	configPath, credentialsPath := awsProcessFixtureConfig(t)
	dir := t.TempDir()
	marker, release := filepath.Join(dir, "ran"), filepath.Join(dir, "release")
	for key, value := range map[string]string{"AWS_CONFIG_FILE": configPath, "AWS_SHARED_CREDENTIALS_FILE": credentialsPath, "AWS_EC2_METADATA_DISABLED": "true", "AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "", "MJ_TEST_MALFORMED_AWS_PROCESS": marker, "MJ_TEST_AWS_PROCESS_SUCCESS": "1", "MJ_TEST_AWS_PROCESS_RELEASE": release, "MJ_TEST_AWS_PROCESS_OWNER": strconv.Itoa(os.Getpid())} {
		t.Setenv(key, value)
	}
	profile := "process"
	cfg, err := LoadAWSConfig(context.Background(), &profile, "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx, cancelOwner := context.WithCancel(context.Background())
	// However the test ends, the retrievals and the processes they started end
	// before the directory is removed.
	var retrievals sync.WaitGroup
	defer func() {
		_ = os.WriteFile(release, nil, 0600)
		cancelOwner()
		retrievals.Wait()
	}()
	retrieve := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		retrievals.Go(func() { _, err := cfg.Credentials.Retrieve(ctx); done <- err })
		return done
	}
	ownerDone := retrieve(ownerCtx)
	deadline := time.After(10 * time.Second)
	var pid int
	for {
		contents, err := os.ReadFile(marker)
		if err == nil {
			pid, err = strconv.Atoi(string(contents))
			if err == nil {
				break
			}
		}
		select {
		case <-deadline:
			t.Fatal("credential process did not start")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterDone := retrieve(waiterCtx)
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter did not return promptly")
	}
	if !client.ProcessIsAlive(uint32(pid)) {
		t.Fatal("cancelled waiter terminated the owner")
	}
	successorDone := retrieve(context.Background())
	cancelOwner()
	select {
	case err := <-ownerDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled owner: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled owner did not return")
	}
	deadline = time.After(5 * time.Second)
	for client.ProcessIsAlive(uint32(pid)) {
		select {
		case <-deadline:
			t.Fatalf("credential subprocess %d survived owner cancellation", pid)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-successorDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waiting caller failed to obtain credentials")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Credentials.Retrieve(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("valid cached credentials were not reused")
	}
	invalidator, ok := cfg.Credentials.(interface{ Invalidate() })
	if !ok {
		t.Fatal("credentials provider does not expose Invalidate")
	}
	invalidator.Invalidate()
	if _, err := cfg.Credentials.Retrieve(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("invalidated credentials were reused: %v", err)
	}
	// Invalidation during a refresh must not wait or let that refresh refill the cache.
	invalidator.Invalidate()
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(release); err != nil {
		t.Fatal(err)
	}
	refreshDone := retrieve(context.Background())
	deadline = time.After(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("refresh did not start")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	invalidated := make(chan struct{})
	go func() { invalidator.Invalidate(); close(invalidated) }()
	select {
	case <-invalidated:
	case <-time.After(2 * time.Second):
		t.Fatal("invalidation waited for refresh")
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-refreshDone; err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Credentials.Retrieve(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("refresh repopulated invalidated cache: %v", err)
	}
}

func TestAWSProfileConfigUsesProfileRegionForRole(t *testing.T) {
	for _, tc := range []struct{ name, profileRegion, envRegion, want string }{
		{"default", "", "", "us-east-1"},
		{"profile", "eu-west-2", "", "eu-west-2"},
		{"environment", "eu-west-2", "ap-south-1", "ap-south-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath, credentialsPath := filepath.Join(dir, "config"), filepath.Join(dir, "credentials")
			ini := "[profile selected]\nrole_arn = arn:aws:iam::123456789012:role/example\nsource_profile = source\n"
			if tc.profileRegion != "" {
				ini += "region = " + tc.profileRegion + "\n"
			}
			if err := os.WriteFile(configPath, []byte(ini), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(credentialsPath, []byte("[source]\naws_access_key_id = sourcekey\naws_secret_access_key = sourcesecret\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if !strings.Contains(r.Header.Get("Authorization"), "/"+tc.want+"/sts/aws4_request") {
					t.Errorf("wrong signing scope: %s", r.Header.Get("Authorization"))
				}
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				if r.Form.Get("Action") != "AssumeRole" {
					t.Errorf("unexpected request: %v", r.Form)
				}
				w.Header().Set("Content-Type", "text/xml")
				_, _ = io.WriteString(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult><Credentials><AccessKeyId>rolekey</AccessKeyId><SecretAccessKey>rolesecret</SecretAccessKey><SessionToken>token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`)
			}))
			defer server.Close()
			for key, value := range map[string]string{"AWS_CONFIG_FILE": configPath, "AWS_SHARED_CREDENTIALS_FILE": credentialsPath, "AWS_REGION": tc.envRegion, "AWS_DEFAULT_REGION": "", "AWS_EC2_METADATA_DISABLED": "true", "AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "", "AWS_ENDPOINT_URL_STS": server.URL} {
				t.Setenv(key, value)
			}
			profile := "selected"
			cfg, err := LoadAWSProfileConfig(context.Background(), &profile)
			if err != nil || cfg.Region != tc.want {
				t.Fatalf("region = %q, error = %v", cfg.Region, err)
			}
			c, err := cfg.Credentials.Retrieve(context.Background())
			if err != nil || c.AccessKeyID != "rolekey" {
				t.Fatalf("role credentials error = %v", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("STS calls = %d", calls.Load())
			}
		})
	}
}

func TestAWSProfileConfigIsolatesCredentialProcess(t *testing.T) {
	configPath, credentialsPath := awsProcessFixtureConfig(t)
	marker := filepath.Join(t.TempDir(), "ran")
	for key, value := range map[string]string{"AWS_CONFIG_FILE": configPath, "AWS_SHARED_CREDENTIALS_FILE": credentialsPath, "AWS_REGION": "", "AWS_DEFAULT_REGION": "", "AWS_EC2_METADATA_DISABLED": "true", "AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "", "MJ_TEST_MALFORMED_AWS_PROCESS": marker, "MJ_TEST_AWS_PROCESS_SUCCESS": "1"} {
		t.Setenv(key, value)
	}
	profile := "process"
	cfg, err := LoadAWSProfileConfig(context.Background(), &profile)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Credentials.(*awsProcessProvider); !ok {
		t.Fatalf("credential_process not isolated: %T", cfg.Credentials)
	}
	c, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil || c.AccessKeyID != "sourcekey" {
		t.Fatalf("credentials error = %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("credential process did not run: %v", err)
	}
}
