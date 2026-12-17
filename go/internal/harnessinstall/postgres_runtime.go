// The PostgreSQL server programs: what Mjolnir's private database server runs
// (internal/pglocal) when the user has not named a server of their own.
//
// The programs are theseus-rs/postgresql-binaries builds of the PostgreSQL
// release (PostgreSQL License), pinned by digest in
// assets/postgres/runtime.json. They are not part of Mjolnir's archives: a
// computer that uses a server of its own never downloads them.

package harnessinstall

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

//go:embed assets/postgres/runtime.json
var postgresRuntimeJSON []byte

// postgresManifest is the pinned releases, the newest first: one for each
// major version that a private server may still have.
type postgresManifest struct {
	Releases []postgresRelease `json:"releases"`
}

type postgresRelease struct {
	Version   string                    `json:"version"`
	Platforms map[string]speechDownload `json:"platforms"`
}

func (r *postgresRelease) major() (int, error) {
	major, _, _ := strings.Cut(r.Version, ".")
	return strconv.Atoi(major)
}

// PostgresPrograms is the directory of one PostgreSQL release's programs.
type PostgresPrograms struct {
	Bin   string
	Major int
	// lease keeps an installation in the cache while this process uses it;
	// nil for programs the system installed.
	lease *core.FileLock
}

// Release lets a later release of Mjolnir remove the installation.
func (p *PostgresPrograms) Release() {
	if p.lease != nil {
		p.lease.Drop()
	}
}

// Program is the path of one of them, such as "initdb".
func (p *PostgresPrograms) Program(name string) string {
	return filepath.Join(p.Bin, postgresProgramFile(name))
}

func postgresProgramFile(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// pinnedPostgresRelease is the pinned release of a major version, or the
// newest one for 0; nil when none is pinned.
func pinnedPostgresRelease(major int) (*postgresRelease, error) {
	var manifest postgresManifest
	if err := json.Unmarshal(postgresRuntimeJSON, &manifest); err != nil {
		return nil, fmt.Errorf("read the pinned PostgreSQL releases: %w", err)
	}
	for index := range manifest.Releases {
		release := &manifest.Releases[index]
		for _, download := range release.Platforms {
			if err := ValidateSHA256(download.Sha256); err != nil {
				return nil, err
			}
		}
		pinned, err := release.major()
		if err != nil {
			return nil, fmt.Errorf("read the pinned PostgreSQL releases: %w", err)
		}
		if major == 0 || major == pinned {
			return release, nil
		}
	}
	return nil, nil
}

// EnsurePostgresPrograms is the programs of the given major version. The
// pinned release is downloaded the first time, and progress hears of it; a
// computer its build does not run on, or that cannot fetch it, uses the
// programs its own packages installed, and so does a major version that is not
// pinned. major 0 is
// whichever a new server gets.
func EnsurePostgresPrograms(ctx context.Context, environment map[string]string, major int, progress func(l10n.Message)) (*PostgresPrograms, error) {
	release, err := pinnedPostgresRelease(major)
	if err != nil {
		return nil, err
	}
	if release != nil {
		unusable, err := release.unusableMark(environment)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(unusable); err == nil {
			// Without the system's programs it is tried again: the system may
			// be newer than it was.
			if installed := SystemPostgresPrograms(ctx, environment, major); installed != nil {
				return installed, nil
			}
		}
		programs, err := release.ensure(ctx, environment, progress)
		var unavailable postgresDownloadFailed
		if errors.As(err, &unavailable) && ctx.Err() == nil {
			if earlier := release.earlier(environment); earlier != nil {
				slog.Warn("could not download the PostgreSQL server; using an earlier one", "path", earlier.Bin, "error", err)
				return earlier, nil
			}
			if installed := SystemPostgresPrograms(ctx, environment, major); installed != nil {
				slog.Warn("could not download the PostgreSQL server; using the one this computer's packages installed", "path", installed.Bin, "error", err)
				return installed, nil
			}
		}
		if err == nil || !errors.Is(err, errPostgresDoesNotRun) {
			return programs, err
		}
		if err := os.WriteFile(unusable, nil, 0o600); err != nil {
			slog.Warn("could not note that the pinned PostgreSQL build does not run here; the next start downloads it again", "error", err)
		}
	}
	if installed := SystemPostgresPrograms(ctx, environment, major); installed != nil {
		return installed, nil
	}
	if release != nil {
		return nil, errPostgresDoesNotRun
	}
	return nil, l10n.NewError("The private database was made with PostgreSQL %d, and its programs are not on this computer. Install the PostgreSQL %d server package, then start Mjolnir again.", major, major)
}

// postgresDownloadFailed is a computer that could not fetch the pinned build.
type postgresDownloadFailed struct{ cause error }

func (e postgresDownloadFailed) Error() string {
	return l10n.F("Mjolnir could not download its PostgreSQL server. Without access to github.com, install PostgreSQL 16 or newer "+
		"with the system's package manager, or name a PostgreSQL server under [database] in config.toml, then start Mjolnir again: %v", e.cause)
}

func (e postgresDownloadFailed) Unwrap() error { return e.cause }

// errPostgresDoesNotRun is a computer the pinned build is not for: another
// processor, or a C library it does not work with.
var errPostgresDoesNotRun = l10n.NewError("Mjolnir's PostgreSQL server does not run on this computer: on Linux it needs glibc 2.34 or newer. Install PostgreSQL 16 or newer with the system's package manager, or name a PostgreSQL server under [database] in config.toml, then start Mjolnir again.")

// unusableMark is the file that says the release did not run here, so that it
// is not downloaded each time to find that out.
func (r *postgresRelease) unusableMark(environment map[string]string) (string, error) {
	root, err := core.PostgresRuntimeCacheRoot(environment)
	return filepath.Join(root, r.Version+".does-not-run"), err
}

func (r *postgresRelease) ensure(ctx context.Context, environment map[string]string, progress func(l10n.Message)) (*PostgresPrograms, error) {
	major, err := r.major()
	if err != nil {
		return nil, err
	}
	download, ok := r.Platforms[harnessPlatformKey()]
	if !ok {
		return nil, errPostgresDoesNotRun
	}
	ctx = core.WithPreparationCancellation(ctx, ctx)
	root, err := core.PostgresRuntimeCacheRoot(environment)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o777); err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		// Whatever this process's umask is, the server's user enters here.
		for _, directory := range []string{filepath.Dir(root), root} {
			if err := os.Chmod(directory, 0o755); err != nil {
				return nil, err
			}
		}
	}
	lockHandle, err := openLock(filepath.Join(root, installLockFile))
	if err != nil {
		return nil, err
	}
	lock, err := lockFile(ctx, lockHandle, false, "PostgreSQL installer")
	if err != nil {
		return nil, err
	}
	defer lock.Drop()

	install := filepath.Join(root, fmt.Sprintf("postgresql-%s-%s", r.Version, download.Sha256[:12]))
	programs := &PostgresPrograms{Bin: filepath.Join(install, "bin"), Major: major}
	if !programs.complete() {
		if progress != nil {
			progress(l10n.Msg("Downloading the PostgreSQL database server (%d MB).", int(download.Bytes/1_000_000)))
		}
		started := time.Now()
		if err := publishPostgres(ctx, root, install, download, environment); err != nil {
			return nil, err
		}
		slog.Info("installed the private PostgreSQL server's programs",
			"version", r.Version, "path", install, "elapsed", time.Since(started))
	}
	leaseFile, err := openPublishedLease(filepath.Join(install, core.LeaseFile))
	if err != nil {
		return nil, err
	}
	if programs.lease, err = lockFile(ctx, leaseFile, true, "PostgreSQL lease"); err != nil {
		return nil, err
	}
	if err := gcLeasedDirectories(root, filepath.Base(install), "PostgreSQL"); err != nil {
		slog.Warn("could not remove earlier PostgreSQL programs; the next start tries again", "path", root, "error", err)
	}
	return programs, nil
}

// earlier is the programs of an earlier release of the same major version that
// are still in the cache, nil when there are none. The next start tries the
// pinned release again.
func (r *postgresRelease) earlier(environment map[string]string) *PostgresPrograms {
	major, err := r.major()
	if err != nil {
		return nil
	}
	root, err := core.PostgresRuntimeCacheRoot(environment)
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		name, _ := strings.CutPrefix(entry.Name(), "postgresql-")
		if found, _, _ := strings.Cut(name, "."); found != strconv.Itoa(major) {
			continue
		}
		programs := &PostgresPrograms{Bin: filepath.Join(root, entry.Name(), "bin"), Major: major}
		if !programs.complete() {
			continue
		}
		lease, err := LeasePostgresPrograms(programs.Bin)
		if err != nil {
			slog.Warn("could not use earlier PostgreSQL programs", "path", programs.Bin, "error", err)
			continue
		}
		programs.lease = lease
		return programs
	}
	return nil
}

// LeasePostgresPrograms keeps an installation in the cache while this process
// uses it. The lease is nil for programs that the system installed.
func LeasePostgresPrograms(bin string) (*core.FileLock, error) {
	path := filepath.Join(filepath.Dir(bin), core.LeaseFile)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	file, err := openPublishedLease(path)
	if err != nil {
		return nil, fmt.Errorf("keep the PostgreSQL programs in %s: %w", bin, err)
	}
	locked, err := harnessTryLock(file, true)
	if err != nil || !locked {
		_ = file.Close()
		return nil, errors.Join(fmt.Errorf("the PostgreSQL programs in %s are being removed", bin), err)
	}
	return core.NewFileLock(file), nil
}

// complete reports whether the programs the server needs are all there.
func (p *PostgresPrograms) complete() bool {
	for _, name := range []string{"postgres", "initdb", "pg_ctl"} {
		if info, err := os.Stat(p.Program(name)); err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// publishPostgres installs the pinned build at install, which appears only
// when it is whole and has run. The caller holds the install lock, so nothing
// else writes in root.
func publishPostgres(ctx context.Context, root, install string, download speechDownload, environment map[string]string) error {
	if err := removeAbandonedStaging(root); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return err
	}
	defer core.RemoveAllLeftover(staging, core.LeftoverScratch)
	archive := filepath.Join(staging, path.Base(download.URL))
	if err := downloadLargeVerifiedAsync(ctx, download.URL, archive, download.Sha256, environment); err != nil {
		return postgresDownloadFailed{cause: err}
	}
	folder := strings.TrimSuffix(strings.TrimSuffix(path.Base(download.URL), ".zip"), ".tar.gz")
	if err := extractNodeArchive(ctx, archive, staging, folder); err != nil {
		return fmt.Errorf("unpack the PostgreSQL server: %w", err)
	}
	extracted := filepath.Join(staging, folder)
	programs := PostgresPrograms{Bin: filepath.Join(extracted, "bin")}
	if !programs.complete() {
		return errors.New("the PostgreSQL archive lacks the server's programs")
	}
	if _, err := programs.version(ctx, environment); err != nil {
		slog.Warn("the pinned PostgreSQL build does not run here", "error", err)
		return errPostgresDoesNotRun
	}
	if os.Geteuid() == 0 {
		if err := readableByAll(extracted); err != nil {
			return err
		}
	}
	lease, err := openLock(filepath.Join(extracted, core.LeaseFile))
	if err != nil {
		return err
	}
	if err := lease.Close(); err != nil {
		return err
	}
	if _, err := os.Lstat(install); err == nil {
		if err := setAsideIncomplete(root, install, "PostgreSQL"); err != nil {
			return err
		}
	}
	if err := publishRename(ctx, extracted, install); err != nil {
		return fmt.Errorf("publish the PostgreSQL server at %s: %w", install, err)
	}
	return nil
}

// readableByAll lets every user run the programs of an installation root
// made.
func readableByAll(install string) error {
	return filepath.WalkDir(install, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type()&fs.ModeSymlink != 0 {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm() | 0o444
		if entry.IsDir() || mode&0o100 != 0 {
			mode |= 0o111
		}
		return os.Chmod(path, mode)
	})
}

var postgresVersionText = regexp.MustCompile(`\(PostgreSQL\) (\d+)`)

// version runs the server program for its major version.
func (p *PostgresPrograms) version(ctx context.Context, environment map[string]string) (int, error) {
	output, err := boundedCommandOutput(ctx, harnessCommand(p.Program("postgres"), []string{"--version"}, environment))
	if err != nil {
		return 0, err
	}
	if output.Status == nil || !output.Status.Success() {
		return 0, fmt.Errorf("postgres --version failed: %s", outputSummary(output))
	}
	match := postgresVersionText.FindSubmatch(output.Stdout)
	if match == nil {
		return 0, fmt.Errorf("postgres --version printed %q", output.Stdout)
	}
	return strconv.Atoi(string(match[1]))
}

// oldestPostgresMajor is the oldest server the store runs on
// (store.minimumPostgresVersion).
const oldestPostgresMajor = 16

// SystemPostgresPrograms is the programs of major that the system's packages
// installed, or of the newest usable version when major is 0; nil without.
func SystemPostgresPrograms(ctx context.Context, environment map[string]string, major int) *PostgresPrograms {
	var directories []string
	// The directories of the Debian and the PostgreSQL project's RPM
	// packages, which are not on PATH.
	for _, pattern := range []string{"/usr/lib/postgresql/*/bin", "/usr/pgsql-*/bin"} {
		found, _ := filepath.Glob(pattern)
		directories = append(directories, found...)
	}
	if onPath, ok, err := FindCommand("postgres", environment); err == nil && ok {
		if resolved, err := core.EvalSymlinks(onPath); err == nil {
			directories = append(directories, filepath.Dir(resolved))
		}
	}
	var best *PostgresPrograms
	for _, directory := range directories {
		candidate := &PostgresPrograms{Bin: directory}
		if !candidate.complete() {
			continue
		}
		version, err := candidate.version(ctx, environment)
		if err != nil || version < oldestPostgresMajor || major != 0 && version != major {
			continue
		}
		candidate.Major = version
		if best == nil || version > best.Major {
			best = candidate
		}
	}
	return best
}

// Command is one of the programs, ready to run with environment.
func (p *PostgresPrograms) Command(name string, args []string, environment map[string]string) *exec.Cmd {
	return harnessCommand(p.Program(name), args, environment)
}
