package checkpoint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

type KeepS3RestoreFile struct {
	Executable bool   `json:"executable,omitempty"`
	Path       string `json:"path"`
	Size       uint64 `json:"size"`
	SHA256     string `json:"sha256"`
	URL        string `json:"url"`
}

type KeepS3RestoreSpec struct {
	StageDir           string              `json:"stage_dir,omitempty"`
	StageMode          string              `json:"stage_mode,omitempty"`
	DestinationKeepDir string              `json:"destination_keep_dir"`
	Files              []KeepS3RestoreFile `json:"files"`
}

// RestoreKeepS3 verifies all objects before replacing the destination.
func RestoreKeepS3(ctx context.Context, spec *KeepS3RestoreSpec, httpClient *http.Client) error {
	if spec == nil || spec.DestinationKeepDir == "" || !filepath.IsAbs(spec.DestinationKeepDir) {
		return errors.New("invalid keep restore destination")
	}
	dest := filepath.Clean(spec.DestinationKeepDir)
	switch spec.StageMode {
	case "":
		if spec.StageDir != "" {
			return errors.New("invalid keep restore stage")
		}
	case "stage", "commit", "abort":
		clean := filepath.Clean(spec.StageDir)
		if !filepath.IsAbs(spec.StageDir) || filepath.Dir(clean) != filepath.Dir(dest) || !strings.HasPrefix(filepath.Base(clean), ".mj-keep-s3-stage-") {
			return errors.New("invalid keep restore stage")
		}
		if err := ensureNoSymlinkedKeepAncestors(clean); err != nil {
			return err
		}
		if spec.StageMode == "abort" {
			if len(spec.Files) != 0 {
				return errors.New("invalid keep restore abort")
			}
			return os.RemoveAll(clean)
		}
	default:
		return errors.New("invalid keep restore stage mode")
	}
	paths := make(map[string]bool, len(spec.Files))
	for _, file := range spec.Files {
		if !utf8.ValidString(file.Path) || file.Path == "" || strings.ContainsAny(file.Path, "\\\x00") || path.IsAbs(file.Path) || filepath.IsAbs(file.Path) || filepath.VolumeName(file.Path) != "" {
			return errors.New("invalid keep restore path")
		}
		for _, part := range strings.Split(file.Path, "/") {
			if part == ".." {
				return errors.New("invalid keep restore path")
			}
		}
		normalized := path.Clean(file.Path)
		if normalized == "." {
			return errors.New("invalid keep restore path")
		}
		if paths[normalized] {
			return errors.New("duplicate keep restore path")
		}
		paths[normalized] = true
		if file.Size >= math.MaxInt64 {
			return errors.New("keep restore file too large")
		}
		hash, err := hex.DecodeString(file.SHA256)
		if err != nil || len(hash) != sha256.Size || strings.ToLower(file.SHA256) != file.SHA256 {
			return errors.New("invalid keep restore hash")
		}
		u, err := url.Parse(file.URL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("invalid keep restore URL")
		}
	}
	for p := range paths {
		for parent := path.Dir(p); parent != "."; parent = path.Dir(parent) {
			if paths[parent] {
				return errors.New("colliding keep restore paths")
			}
		}
	}
	if err := ensureNoSymlinkedKeepAncestors(dest); err != nil {
		return err
	}
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	if err := ensureNoSymlinkedKeepAncestors(dest); err != nil {
		return err
	}
	var stage string
	var err error
	if spec.StageMode == "" {
		stage, err = os.MkdirTemp(parent, ".mj-keep-s3-stage-*")
	} else {
		stage = filepath.Clean(spec.StageDir)
		err = os.Mkdir(stage, 0700)
		if errors.Is(err, os.ErrExist) {
			err = nil
		}
		if err == nil {
			err = ensureNoSymlinkedKeepAncestors(stage)
		}
	}
	if err != nil {
		return err
	}
	if spec.StageMode != "stage" {
		defer func() { _ = os.RemoveAll(stage) }()
	}

	client := http.Client{}
	if httpClient != nil {
		client = *httpClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for _, file := range spec.Files {
		if err := restoreKeepS3File(ctx, &client, stage, file); err != nil {
			return err
		}
	}
	if spec.StageMode == "stage" {
		return nil
	}
	if err := ensureNoSymlinkedKeepAncestors(dest); err != nil {
		return err
	}
	swap, err := swapStagedKeepDir(stage, dest)
	if err != nil {
		return err
	}
	defer swap.rollback()
	swap.commit()
	return nil
}

func restoreKeepS3File(ctx context.Context, client *http.Client, stage string, file KeepS3RestoreFile) error {
	components := strings.Split(path.Clean(file.Path), "/")
	dir := stage
	for _, component := range components[:len(components)-1] {
		dir = filepath.Join(dir, component)
		err := os.Mkdir(dir, 0700)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create keep directory: %w", err)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("unsafe keep directory")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, file.URL, nil)
	if err != nil {
		return errors.New("invalid keep restore request")
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("keep restore download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("keep restore download returned status %d", resp.StatusCode)
	}
	mode := os.FileMode(0600)
	if file.Executable {
		mode = 0700
	}
	out, err := os.OpenFile(filepath.Join(dir, components[len(components)-1]), os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("create staged keep file: %w", err)
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, hash), io.LimitReader(resp.Body, int64(file.Size)+1))
	if copyErr == nil && uint64(n) != file.Size {
		copyErr = errors.New("keep restore size mismatch")
	}
	if copyErr == nil && hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
		copyErr = errors.New("keep restore hash mismatch")
	}
	if copyErr == nil {
		copyErr = out.Chmod(mode)
	}
	if copyErr == nil {
		copyErr = out.Sync()
	}
	closeErr := out.Close()
	if copyErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if copyErr.Error() == "keep restore size mismatch" || copyErr.Error() == "keep restore hash mismatch" {
			return copyErr
		}
		return errors.New("keep restore file verification or write failed")
	}
	return closeErr
}
