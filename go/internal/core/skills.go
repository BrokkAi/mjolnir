// Port of mj-core/src/skills/mod.rs.

// Harness skills whitelist and its deterministic wire archive.
//
// A profile's skills tree is user-managed content, not a rotating secret, so
// unlike credentials it syncs in one direction only: the controller-side
// canonical home is authoritative and every live session converges to it.
// This module owns the whole interpretation — which directories each harness
// syncs, how a tree becomes a fingerprinted archive, and how an archive is
// installed — with no relay, async, or process dependencies, so every rule
// is testable in isolation.

package core

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// SkillsScope is whether an agent can use the user's host CLI and
// configuration.
type SkillsScope int

const (
	SkillsScopeLocalhost SkillsScope = iota
	SkillsScopeIsolated
)

// SkillSources are the host paths supplying user skills, in increasing
// precedence: the shared cross-harness directory, then the harness's own
// home. A nil path is absent (Rust's Option<PathBuf>).
type SkillSources struct {
	SharedDir   *string
	HarnessHome *string
}

// CanonicalSkillSources are the canonical sources of kind on this host:
// `~/.agents/skills` and the harness's canonical user home.
func CanonicalSkillSources(kind HarnessKind) SkillSources {
	var userHome, xdgConfigHome *string
	if home, ok := UserHome(); ok {
		userHome = &home
	}
	if config, ok := os.LookupEnv("XDG_CONFIG_HOME"); ok {
		xdgConfigHome = &config
	}
	return CanonicalSkillSourcesIn(kind, userHome, xdgConfigHome)
}

// CanonicalSkillSourcesIn is CanonicalSkillSources with explicit environment
// inputs.
func CanonicalSkillSourcesIn(kind HarnessKind, userHome, xdgConfigHome *string) SkillSources {
	var sources SkillSources
	if userHome != nil {
		shared := filepath.Join(*userHome, ".agents/skills")
		sources.SharedDir = &shared
	}
	if home, ok := kind.CanonicalHomeIn(userHome, xdgConfigHome); ok {
		sources.HarnessHome = &home
	}
	return sources
}

// SkillSourcesForHome is a single home and no shared directory.
func SkillSourcesForHome(home string) SkillSources {
	return SkillSources{HarnessHome: &home}
}

// SkillSourcesLayered is a shared directory under a harness home.
func SkillSourcesLayered(sharedDir, harnessHome string) SkillSources {
	return SkillSources{SharedDir: &sharedDir, HarnessHome: &harnessHome}
}

// Describe names the sources for a diagnostic, as Rust's `{:?}` of the two
// options shows them.
func (s SkillSources) Describe(kind HarnessKind) string {
	optional := func(path *string) string {
		if path == nil {
			return "None"
		}
		return "Some(" + RustOsStrDebug(*path) + ")"
	}
	return fmt.Sprintf("shared %s, %s home %s", optional(s.SharedDir), kind.ID(), optional(s.HarnessHome))
}

// MaxSkillsArchiveBytes: skills archives travel base64-encoded inside an
// 8 MiB relay frame. The cap applies to the archive as it is sent, so to the
// compressed size of a HELSKIL2 archive, and keeps the encoded payload,
// envelope, and a credential payload comfortably inside one frame each way.
const MaxSkillsArchiveBytes = 4 * 1024 * 1024

// MaxSkillsFileBytes: a single skill file whose compressed size is above this
// is almost certainly a checked-in binary, not a skill. The size is measured
// by compressing the file alone. A file of at most this many bytes fits
// without being measured, and a text file of several megabytes compresses
// well under it.
const MaxSkillsFileBytes uint64 = 1024 * 1024

const MaxSkillsFiles = 1024

// MaxSkillsTreeBytes is the uncompressed size of a whole skills tree, as its
// HELSKIL1 encoding. Real skills reach the compressed archive limit long
// before this one. It stops a small compressed archive from inflating into
// more memory than a worker should spend, and a file larger than this is
// never read.
const MaxSkillsTreeBytes uint64 = 64 * 1024 * 1024

// plainMagic marks an archive whose entries are stored as they are.
const plainMagic = "HELSKIL1"

// gzipMagic marks an archive whose body, everything a HELSKIL1 archive holds
// after its magic, is gzip-compressed.
const gzipMagic = "HELSKIL2"

// SkillsArchiveFormat is how an archive is written for the wire. Both formats
// carry the same entries, and an archive's fingerprint does not depend on
// which one carries it. Each format has its own size limits, applied when a
// tree is collected for it and again when an archive is read.
type SkillsArchiveFormat int

const (
	// SkillsArchiveFormatPlain is HELSKIL1: every file stored as it is. The
	// per-file and per-archive limits apply to raw sizes.
	SkillsArchiveFormatPlain SkillsArchiveFormat = iota
	// SkillsArchiveFormatGzip is HELSKIL2: the HELSKIL1 body, gzip-compressed
	// at the default level. The per-file and per-archive limits apply to
	// compressed sizes.
	SkillsArchiveFormatGzip
)

// sizeProblem says why a file of length bytes cannot travel in this format,
// judged before reading it.
func (f SkillsArchiveFormat) sizeProblem(length uint64) (string, bool) {
	switch f {
	case SkillsArchiveFormatPlain:
		if length > MaxSkillsFileBytes {
			return fmt.Sprintf("is %d bytes, above the %d byte limit of an uncompressed skills archive", length, MaxSkillsFileBytes), true
		}
	case SkillsArchiveFormatGzip:
		if length > MaxSkillsTreeBytes {
			return fmt.Sprintf("is %d bytes, above the %d byte limit for a whole uncompressed skills tree", length, MaxSkillsTreeBytes), true
		}
	}
	return "", false
}

type skillsFileGzipEntry struct {
	fingerprint [32]byte
	compressed  uint64
}

// skillsFileGzipCache replaces each source slot's oversized-file map after a
// completed walk so removed files do not linger.
var skillsFileGzipCache = struct {
	sync.RWMutex
	retainGen uint64
	slots     map[skillsGzipKey]map[string]skillsFileGzipEntry
}{slots: make(map[skillsGzipKey]map[string]skillsFileGzipEntry)}

// contentProblem says why a file holding bytes cannot travel in this format.
func (f SkillsArchiveFormat) contentProblem(path string, bytes []byte, prev, next map[string]skillsFileGzipEntry) (string, bool) {
	length := uint64(len(bytes))
	if problem, ok := f.sizeProblem(length); ok {
		return problem, true
	}
	if f == SkillsArchiveFormatPlain || length <= MaxSkillsFileBytes {
		return "", false
	}
	fingerprint := sha256.Sum256(bytes)
	var compressed uint64
	if cached, found := prev[path]; found && cached.fingerprint == fingerprint {
		compressed = cached.compressed
	} else {
		compressed = gzipLen(func(w io.Writer) error { _, err := w.Write(bytes); return err })
	}
	if next != nil {
		next[path] = skillsFileGzipEntry{fingerprint, compressed}
	}
	if compressed > MaxSkillsFileBytes {
		return fmt.Sprintf("is %d bytes and compresses to %d bytes, above the %d byte limit", length, compressed, MaxSkillsFileBytes), true
	}
	return "", false
}

// gzipLen is the number of bytes gzip writes, at the archive's level, for
// what write puts into it.
func gzipLen(write func(w io.Writer) error) uint64 {
	var count byteCount
	encoder := gzip.NewWriter(&count)
	if err := write(encoder); err != nil {
		panic("counting bytes cannot fail")
	}
	if err := encoder.Close(); err != nil {
		panic("counting bytes cannot fail")
	}
	return uint64(count)
}

// byteCount is a writer that keeps only the number of bytes written to it.
type byteCount uint64

func (c *byteCount) Write(buf []byte) (int, error) {
	*c += byteCount(len(buf))
	return len(buf), nil
}

// SkillsSyncState is non-secret metadata about one copy of a skills tree.
// Fingerprints compare trees; there is no freshness concept because the
// controller copy always wins.
type SkillsSyncState struct {
	Present     bool
	Fingerprint string
}

type SkillsEntry struct {
	// Path is home-relative, /-separated, always inside a synced directory.
	Path  string
	Bytes []byte
}

// SkillsArchive is a deterministic, fingerprintable snapshot of every synced
// skills tree in one harness home.
type SkillsArchive struct {
	entries []SkillsEntry
}

// ForSession selects the managed skill for this target without scanning the
// profile again.
func (a SkillsArchive) ForSession(kind HarnessKind, scope SkillsScope, format SkillsArchiveFormat) (SkillsArchive, error) {
	return a.forSession(kind, scope, format, nil)
}

// ForSessionFromSources reuses a verified gzip size for this source slot.
func (a SkillsArchive) ForSessionFromSources(kind HarnessKind, sources SkillSources, scope SkillsScope, format SkillsArchiveFormat) (SkillsArchive, error) {
	key := makeSkillsGzipKey(kind, sources, scope)
	return a.forSession(kind, scope, format, &key)
}

func (a SkillsArchive) forSession(kind HarnessKind, scope SkillsScope, format SkillsArchiveFormat, key *skillsGzipKey) (SkillsArchive, error) {
	directory := MjSkillDirectory(kind)
	entries := make([]SkillsEntry, 0, len(a.entries))
	for _, entry := range a.entries {
		if !within(entry.Path, directory) {
			entries = append(entries, entry)
		}
	}
	if scope == SkillsScopeLocalhost {
		entries = append(entries, ManagedSkills(kind)...)
		sortSkillsEntries(entries)
	}
	if len(entries) > MaxSkillsFiles {
		return SkillsArchive{}, fmt.Errorf("skills tree has more than %d files", MaxSkillsFiles)
	}
	archive := SkillsArchive{entries: entries}
	if err := archive.ensureFitsCached(format, "session skills tree", key); err != nil {
		return SkillsArchive{}, err
	}
	return archive, nil
}

func (a *SkillsArchive) Entries() []SkillsEntry { return a.entries }

func (a *SkillsArchive) IsEmpty() bool { return len(a.entries) == 0 }

func (a *SkillsArchive) State() SkillsSyncState {
	return SkillsSyncState{Present: len(a.entries) != 0, Fingerprint: a.Fingerprint()}
}

// Fingerprint is SHA-256 over the HELSKIL1 encoding, whichever format carries
// the archive, so a fingerprint does not change with the wire format.
// Collection sorts entries, so two homes holding the same tree fingerprint
// identically.
func (a *SkillsArchive) Fingerprint() string {
	h := sha256.New()
	_, _ = io.WriteString(h, plainMagic)
	if err := a.writeBody(h); err != nil {
		panic("hashing cannot fail")
	}
	return LowerHex(h.Sum(nil))
}

func (a *SkillsArchive) Encode(format SkillsArchiveFormat) []byte {
	switch format {
	case SkillsArchiveFormatPlain:
		out := bytes.NewBuffer(make([]byte, 0, a.plainLen()))
		out.WriteString(plainMagic)
		if err := a.writeBody(out); err != nil {
			panic("writing into memory cannot fail")
		}
		return out.Bytes()
	default:
		var out bytes.Buffer
		out.WriteString(gzipMagic)
		encoder := gzip.NewWriter(&out)
		if err := a.writeBody(encoder); err != nil {
			panic("compressing into memory cannot fail")
		}
		if err := encoder.Close(); err != nil {
			panic("compressing into memory cannot fail")
		}
		return out.Bytes()
	}
}

// plainLen is the number of bytes in the HELSKIL1 encoding, counted without
// writing it.
func (a *SkillsArchive) plainLen() int {
	total := len(plainMagic) + 4
	for _, entry := range a.entries {
		total += 4 + len(entry.Path) + 8 + len(entry.Bytes)
	}
	return total
}

type skillsGzipKey struct {
	kind               HarnessKind
	hasShared, hasHome bool
	shared, home       string
	scope              SkillsScope
}
type skillsGzipEntry struct {
	fingerprint string
	compressed  uint64
}

var skillsGzipCache = struct {
	sync.RWMutex
	retainGen uint64
	entries   map[skillsGzipKey]skillsGzipEntry
}{entries: make(map[skillsGzipKey]skillsGzipEntry)}

// RetainSkillsGzipCache drops cached archive and oversized-file gzip lengths
// whose source home no longer matches any configured profile or its canonical
// harness skills home.
func RetainSkillsGzipCache(profiles map[string]HarnessProfile) {
	type homeKey struct {
		kind    HarnessKind
		hasHome bool
		home    string
	}
	keep := make(map[homeKey]struct{}, len(profiles)*2)
	for _, profile := range profiles {
		keep[homeKey{kind: profile.Kind, hasHome: true, home: profile.Home}] = struct{}{}
		canonical := CanonicalSkillSources(profile.Kind)
		if canonical.HarnessHome != nil {
			keep[homeKey{kind: profile.Kind, hasHome: true, home: *canonical.HarnessHome}] = struct{}{}
		} else {
			keep[homeKey{kind: profile.Kind}] = struct{}{}
		}
	}
	skillsGzipCache.Lock()
	skillsGzipCache.retainGen++
	for key := range skillsGzipCache.entries {
		if _, ok := keep[homeKey{kind: key.kind, hasHome: key.hasHome, home: key.home}]; !ok {
			delete(skillsGzipCache.entries, key)
		}
	}
	skillsGzipCache.Unlock()
	skillsFileGzipCache.Lock()
	skillsFileGzipCache.retainGen++
	for key := range skillsFileGzipCache.slots {
		if _, ok := keep[homeKey{kind: key.kind, hasHome: key.hasHome, home: key.home}]; !ok {
			delete(skillsFileGzipCache.slots, key)
		}
	}
	skillsFileGzipCache.Unlock()
}

func makeSkillsGzipKey(kind HarnessKind, sources SkillSources, scope SkillsScope) skillsGzipKey {
	key := skillsGzipKey{kind: kind, scope: scope, hasShared: sources.SharedDir != nil, hasHome: sources.HarnessHome != nil}
	if sources.SharedDir != nil {
		key.shared = *sources.SharedDir
	}
	if sources.HarnessHome != nil {
		key.home = *sources.HarnessHome
	}
	return key
}

// ensureFits fails unless this archive can travel in format. tree names the
// tree in the error.
func (a *SkillsArchive) ensureFits(format SkillsArchiveFormat, tree string) error {
	return a.ensureFitsCached(format, tree, nil)
}

func (a *SkillsArchive) ensureFitsCached(format SkillsArchiveFormat, tree string, key *skillsGzipKey) error {
	plain := a.plainLen()
	switch format {
	case SkillsArchiveFormatPlain:
		if plain > MaxSkillsArchiveBytes {
			return fmt.Errorf("%s encodes to %d bytes, above the %d byte limit of an uncompressed skills archive", tree, plain, MaxSkillsArchiveBytes)
		}
	case SkillsArchiveFormatGzip:
		if uint64(plain) > MaxSkillsTreeBytes {
			return fmt.Errorf("%s is %d bytes uncompressed, above the %d byte limit", tree, plain, MaxSkillsTreeBytes)
		}
		bodyLen := uint64(plain - len(plainMagic))
		// RFC 1952 uses 18 header/trailer bytes; Go flate flushes at
		// 16384 tokens with 5 stored-block header bytes per block, plus
		// up to 5 bytes for the closing empty stored block (header,
		// length, and complement).
		if bodyLen+(bodyLen/16384+1)*5+23+uint64(len(gzipMagic)) <= MaxSkillsArchiveBytes {
			return nil
		}
		var compressed uint64
		var fingerprint string
		var startGen uint64
		var found bool
		if key != nil {
			fingerprint = a.Fingerprint()
			skillsGzipCache.RLock()
			startGen = skillsGzipCache.retainGen
			cached, ok := skillsGzipCache.entries[*key]
			skillsGzipCache.RUnlock()
			if ok && cached.fingerprint == fingerprint {
				compressed, found = cached.compressed, true
			}
		}
		if !found {
			compressed = uint64(len(gzipMagic)) + gzipLen(a.writeBody)
			if key != nil {
				skillsGzipCache.Lock()
				if skillsGzipCache.retainGen == startGen {
					skillsGzipCache.entries[*key] = skillsGzipEntry{fingerprint, compressed}
				}
				skillsGzipCache.Unlock()
			}
		}
		if compressed > MaxSkillsArchiveBytes {
			return fmt.Errorf("%s compresses to %d bytes, above the %d byte limit", tree, compressed, MaxSkillsArchiveBytes)
		}
	}
	return nil
}

// writeBody writes everything an archive holds after its magic: the entry
// count, then each entry's path and contents, each preceded by its length.
func (a *SkillsArchive) writeBody(out io.Writer) error {
	var buf [12]byte
	binary.LittleEndian.PutUint32(buf[:4], uint32(len(a.entries)))
	if _, err := out.Write(buf[:4]); err != nil {
		return err
	}
	for _, entry := range a.entries {
		binary.LittleEndian.PutUint32(buf[:4], uint32(len(entry.Path)))
		binary.LittleEndian.PutUint64(buf[4:], uint64(len(entry.Bytes)))
		for _, part := range [][]byte{buf[:4], []byte(entry.Path), buf[4:], entry.Bytes} {
			if _, err := out.Write(part); err != nil {
				return err
			}
		}
	}
	return nil
}

// DecodeSkillsArchive parses an untrusted archive in either format. Every
// rule that keeps an install inside the whitelist is enforced here and again
// at install time: relative /-separated paths, no traversal, sorted and
// unique, within caps.
func DecodeSkillsArchive(bytes []byte) (SkillsArchive, error) {
	if len(bytes) > MaxSkillsArchiveBytes {
		return SkillsArchive{}, fmt.Errorf("skills archive is %d bytes, above the %d byte limit", len(bytes), MaxSkillsArchiveBytes)
	}
	cursor := cursor{data: bytes}
	magic, err := cursor.take(len(plainMagic))
	if err != nil {
		return SkillsArchive{}, err
	}
	switch string(magic) {
	case plainMagic:
		return decodeSkillsArchiveBody(cursor.rest(), SkillsArchiveFormatPlain)
	case gzipMagic:
		limit := MaxSkillsTreeBytes - uint64(len(plainMagic))
		body, err := inflate(cursor.rest(), limit)
		if err != nil {
			return SkillsArchive{}, err
		}
		return decodeSkillsArchiveBody(body, SkillsArchiveFormatGzip)
	}
	return SkillsArchive{}, errors.New("skills archive has a bad magic header")
}

// decodeSkillsArchiveBody parses the body of an archive that arrived in
// format.
func decodeSkillsArchiveBody(body []byte, format SkillsArchiveFormat) (SkillsArchive, error) {
	cursor := cursor{data: body}
	count32, err := cursor.u32()
	if err != nil {
		return SkillsArchive{}, err
	}
	count := int(count32)
	if count > MaxSkillsFiles {
		return SkillsArchive{}, fmt.Errorf("skills archive holds %d files, above the %d file limit", count, MaxSkillsFiles)
	}
	entries := make([]SkillsEntry, 0, count)
	for range count {
		pathLen, err := cursor.u32()
		if err != nil {
			return SkillsArchive{}, err
		}
		pathBytes, err := cursor.take(int(pathLen))
		if err != nil {
			return SkillsArchive{}, err
		}
		if err := skillsUTF8Error(pathBytes); err != nil {
			return SkillsArchive{}, fmt.Errorf("skills archive path is not valid UTF-8: %w", err)
		}
		path := string(pathBytes)
		if err := validateArchivePath(path); err != nil {
			return SkillsArchive{}, err
		}
		if len(entries) > 0 && entries[len(entries)-1].Path >= path {
			return SkillsArchive{}, errors.New("skills archive paths are not sorted and unique")
		}
		dataLen64, err := cursor.u64()
		if err != nil {
			return SkillsArchive{}, err
		}
		if dataLen64 > math.MaxInt {
			return SkillsArchive{}, errors.New("skills archive entry length overflows usize")
		}
		dataLen := int(dataLen64)
		// The per-file limit of a compressed archive is on each file's
		// compressed size, which only compressing the file again could
		// check. Its entries are bounded by the inflated size instead.
		if format == SkillsArchiveFormatPlain && dataLen64 > MaxSkillsFileBytes {
			return SkillsArchive{}, fmt.Errorf("skills archive entry %s is %d bytes, above the %d byte limit", path, dataLen, MaxSkillsFileBytes)
		}
		data, err := cursor.take(dataLen)
		if err != nil {
			return SkillsArchive{}, err
		}
		entries = append(entries, SkillsEntry{Path: path, Bytes: slices.Clone(data)})
	}
	if len(cursor.rest()) != 0 {
		return SkillsArchive{}, errors.New("skills archive has trailing bytes")
	}
	return SkillsArchive{entries: entries}, nil
}

// inflate inflates the gzip body of a HELSKIL2 archive. limit bounds the
// inflated size, so a small hostile archive cannot make the reader allocate
// without bound.
func inflate(compressed []byte, limit uint64) ([]byte, error) {
	source := bytes.NewReader(compressed)
	decoder, err := gzip.NewReader(source)
	if err != nil {
		return nil, fmt.Errorf("skills archive body is not valid gzip: %w", err)
	}
	// One gzip member, as Rust's GzDecoder reads; anything after it is
	// trailing bytes.
	decoder.Multistream(false)
	readLimit := limit
	if readLimit < math.MaxUint64 {
		readLimit++
	}
	body, err := io.ReadAll(io.LimitReader(decoder, int64(min(readLimit, math.MaxInt64))))
	if err != nil {
		return nil, fmt.Errorf("skills archive body is not valid gzip: %w", err)
	}
	if uint64(len(body)) > limit {
		return nil, fmt.Errorf("skills archive inflates to more than %d bytes", limit)
	}
	if source.Len() != 0 {
		return nil, errors.New("skills archive has trailing bytes")
	}
	return body, nil
}

// links is how a collection treats a symbolic link inside a skills tree.
type links int

const (
	// linksSkip leaves it out. A session's own home holds only the regular
	// files staging and installs wrote, and its worker never reads outside
	// them.
	linksSkip links = iota
	// linksFollow reads through it, as launch staging copies a profile home.
	linksFollow
)

// CollectSkills snapshots the synced skills trees of one home. A home without
// any synced directory collects as an empty archive, which compares equal to
// a session in the same state. Symlinks inside the tree are skipped: this is
// how a worker reads its session's staged home. CollectProfileSkills reads
// the profile home that launch staging copies from instead.
//
// Both leave out the paths the harness maintains itself
// (HarnessKind.HarnessOwnedSkillPaths), such as the skills Claude Code syncs
// from the user's claude.ai account: the harness keeps its own copy current
// in every home, so Mjolnir neither compares nor copies it.
//
// The tree is collected for the compressed format a current worker reads.
func CollectSkills(kind HarnessKind, home string) (SkillsArchive, error) {
	return collect(kind, home, linksSkip, SkillsArchiveFormatGzip)
}

// CollectProfileSkills snapshots a profile home's synced skills trees the way
// launch staging copies them: through symbolic links, skipping a link whose
// target is missing and a directory that links back into itself. A session
// whose home was staged from this profile then fingerprints the same as this
// archive.
func CollectProfileSkills(kind HarnessKind, home string) (SkillsArchive, error) {
	return collect(kind, home, linksFollow, SkillsArchiveFormatGzip)
}

func collect(kind HarnessKind, home string, links links, format SkillsArchiveFormat) (SkillsArchive, error) {
	archive, err := collectFilesFromSources(kind, SkillSourcesForHome(home), links, format)
	if err != nil {
		return SkillsArchive{}, err
	}
	if len(archive.entries) > MaxSkillsFiles {
		return SkillsArchive{}, fmt.Errorf("skills tree has more than %d files", MaxSkillsFiles)
	}
	if err := archive.ensureFits(format, "skills tree under "+home); err != nil {
		return SkillsArchive{}, err
	}
	return archive, nil
}

// HarnessOverriddenSkillNames are the names in the harness layer that
// replace complete shared entries: every top-level entry of harnessRoot that
// is not harness-owned and resolves to something.
func HarnessOverriddenSkillNames(kind HarnessKind, dir string, harnessRoot string) (map[string]struct{}, error) {
	names := map[string]struct{}{}
	if info, err := os.Stat(harnessRoot); err != nil || !info.IsDir() {
		return names, nil
	}
	children, err := os.ReadDir(harnessRoot)
	if err != nil {
		return nil, fmt.Errorf("list skills directory %s: %w", harnessRoot, err)
	}
	for _, child := range children {
		name := child.Name()
		if utf8.ValidString(name) && slices.Contains(kind.HarnessOwnedSkillPaths(), dir+"/"+name) {
			continue
		}
		if _, err := os.Stat(filepath.Join(harnessRoot, name)); err == nil {
			names[name] = struct{}{}
		}
	}
	return names, nil
}

// collectFilesFromSources collects every file of the synced trees that can
// travel in format on its own, without the limits on the whole archive. Where
// the harness's own home and the shared directory both hold a top-level
// entry of a name, the harness entry replaces the shared one completely, so
// files of two versions of a skill never mix; the shared entry is skipped
// before the walk descends into it.
func collectFilesFromSources(kind HarnessKind, sources SkillSources, links links, format SkillsArchiveFormat) (SkillsArchive, error) {
	var slotKey skillsGzipKey
	var startGen uint64
	var prevFiles, nextFiles map[string]skillsFileGzipEntry
	if format == SkillsArchiveFormatGzip {
		slotKey = makeSkillsGzipKey(kind, sources, SkillsScopeIsolated)
		skillsFileGzipCache.RLock()
		startGen = skillsFileGzipCache.retainGen
		prevFiles = skillsFileGzipCache.slots[slotKey]
		skillsFileGzipCache.RUnlock()
		nextFiles = map[string]skillsFileGzipEntry{}
	}
	var entries []SkillsEntry
	for _, dir := range kind.SyncedSkillDirs() {
		walk := walk{
			links:        links,
			format:       format,
			harnessOwned: kind.HarnessOwnedSkillPaths(),
			prevGzip:     prevFiles,
			nextGzip:     nextFiles,
		}
		var harnessRoot *string
		overridden := map[string]struct{}{}
		if sources.HarnessHome != nil {
			root := filepath.Join(*sources.HarnessHome, dir)
			harnessRoot = &root
			var err error
			if overridden, err = HarnessOverriddenSkillNames(kind, dir, root); err != nil {
				return SkillsArchive{}, err
			}
		}
		if dir == "skills" && sources.SharedDir != nil {
			root := *sources.SharedDir
			if info, err := os.Stat(root); err == nil && info.IsDir() {
				if err := collectTree(root, dir, &entries, walk, nil, overridden); err != nil {
					return SkillsArchive{}, fmt.Errorf("collect skills from %s: %w", root, err)
				}
			}
		}
		if harnessRoot != nil {
			if info, err := os.Stat(*harnessRoot); err == nil && info.IsDir() {
				if err := collectTree(*harnessRoot, dir, &entries, walk, nil, nil); err != nil {
					return SkillsArchive{}, fmt.Errorf("collect skills from %s: %w", *harnessRoot, err)
				}
			}
		}
	}
	if format == SkillsArchiveFormatGzip {
		skillsFileGzipCache.Lock()
		if skillsFileGzipCache.retainGen == startGen {
			if len(nextFiles) == 0 {
				delete(skillsFileGzipCache.slots, slotKey)
			} else {
				skillsFileGzipCache.slots[slotKey] = nextFiles
			}
		}
		skillsFileGzipCache.Unlock()
	}
	sortSkillsEntries(entries)
	return SkillsArchive{entries: entries}, nil
}

// SessionSkillsFromSources is SessionSkills over explicit sources.
func SessionSkillsFromSources(kind HarnessKind, sources SkillSources, format SkillsArchiveFormat, scope SkillsScope) (SkillsArchive, error) {
	collected, err := collectFilesFromSources(kind, sources, linksFollow, format)
	if err != nil {
		return SkillsArchive{}, err
	}
	return collected.ForSessionFromSources(kind, sources, scope, format)
}

// SessionSkills is the skills tree a session gets: the user's own skills from
// home, plus the host CLI skill on localhost. The reserved mj directory is
// replaced on localhost and excluded entirely on isolated targets.
//
// Launch staging and the credential-sync push both reserve the complete mj
// directory. They must agree on scope or the first reconciliation would
// reinstall a host skill on an isolated target.
//
// The tree is collected for format, the format the session's worker reads, so
// a file too large for that format is left out on both sides.
func SessionSkills(kind HarnessKind, home string, format SkillsArchiveFormat, scope SkillsScope) (SkillsArchive, error) {
	return SessionSkillsFromSources(kind, SkillSourcesForHome(home), format, scope)
}

// walk is how one collection walks a skills tree.
type walk struct {
	links links
	// format is the format the tree is collected for, which decides the
	// per-file limit.
	format SkillsArchiveFormat
	// prevGzip is the immutable oversized-file digest map from the prior walk;
	// nextGzip collects entries observed during this walk.
	prevGzip map[string]skillsFileGzipEntry
	nextGzip map[string]skillsFileGzipEntry
	// harnessOwned holds home-relative paths the harness maintains itself;
	// the walk leaves them out (HarnessKind.HarnessOwnedSkillPaths).
	harnessOwned []string
}

// collectTree walks root. entered holds the resolved directories already
// entered on this branch of the walk, which stops a followed link that points
// back at an ancestor.
func collectTree(root string, prefix string, entries *[]SkillsEntry, walk walk, entered []string, skipTopLevel map[string]struct{}) error {
	links := walk.links
	entered = slices.Clone(entered)
	if links == linksFollow {
		resolved, err := Canonicalize(root)
		if err != nil {
			return fmt.Errorf("resolve skills directory %s: %w", root, err)
		}
		if slices.Contains(entered, resolved) {
			return nil
		}
		entered = append(entered, resolved)
	}
	children, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, child := range children {
		name := child.Name()
		path := filepath.Join(root, name)
		if _, skipped := skipTopLevel[name]; skipped {
			continue
		}
		if !utf8.ValidString(name) {
			skipSkillFile(path, "name is not valid UTF-8")
			continue
		}
		relative := prefix + "/" + name
		if slices.Contains(walk.harnessOwned, relative) {
			continue
		}
		metadata, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if metadata.Mode()&fs.ModeSymlink != 0 {
			if links == linksSkip {
				continue
			}
			metadata, err = os.Stat(path)
			if errors.Is(err, fs.ErrNotExist) {
				// Staging skips a link whose target is gone, so the
				// canonical tree leaves it out as well.
				continue
			}
			if err != nil {
				return fmt.Errorf("read skills link %s: %w", path, err)
			}
		}
		if metadata.IsDir() {
			if err := collectTree(path, relative, entries, walk, entered, nil); err != nil {
				return err
			}
			continue
		}
		if !metadata.Mode().IsRegular() {
			continue
		}
		// One file that cannot travel must not stop the rest of the tree from
		// syncing. Both sides of the sync skip it the same way, so their
		// fingerprints still agree. A session keeps the copy staging gave it
		// until a later push rebuilds the tree from the archive without it.
		if problem, ok := walk.format.sizeProblem(uint64(metadata.Size())); ok {
			skipSkillFile(path, problem)
			continue
		}
		if len(*entries) >= MaxSkillsFiles {
			return fmt.Errorf("skills tree has more than %d files", MaxSkillsFiles)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			skipSkillFile(path, fmt.Sprintf("could not be read: %v", err))
			continue
		}
		if problem, ok := walk.format.contentProblem(path, data, walk.prevGzip, walk.nextGzip); ok {
			skipSkillFile(path, problem)
			continue
		}
		*entries = append(*entries, SkillsEntry{Path: relative, Bytes: data})
	}
	return nil
}

// skipSkillFile leaves one skill file out of a collection, saying so the
// first time.
func skipSkillFile(path string, problem string) {
	message := "skills file " + problem + "; leaving it out of skills sync"
	if firstReportOfSkippedSkill(path) {
		slog.Warn(message, "path", path)
	} else {
		slog.Debug(message, "path", path)
	}
}

var (
	reportedSkippedSkillsMu sync.Mutex
	reportedSkippedSkills   = map[string]struct{}{}
)

// firstReportOfSkippedSkill is whether this process has not yet reported
// skipping path. Collection runs on every sync poll, so a file that stays too
// large would otherwise be reported once a minute for the life of the worker.
func firstReportOfSkippedSkill(path string) bool {
	reportedSkippedSkillsMu.Lock()
	defer reportedSkippedSkillsMu.Unlock()
	if _, ok := reportedSkippedSkills[path]; ok {
		return false
	}
	reportedSkippedSkills[path] = struct{}{}
	return true
}

// InstallSkills replaces a session home's synced skills trees with an
// archive's contents.
//
// Each synced directory is built beside the destination and swapped in, so a
// failure mid-install never leaves a half-written tree. A symlinked
// destination is refused rather than followed, and entry paths outside the
// harness's synced directories are rejected outright.
//
// The paths the harness maintains itself (HarnessKind.HarnessOwnedSkillPaths)
// are not Mjolnir's to replace: an archive entry inside one is ignored like
// any other entry outside the whitelist, and whatever the session home holds
// there moves into the new tree unchanged.
func InstallSkills(kind HarnessKind, home string, archive *SkillsArchive) error {
	harnessOwned := kind.HarnessOwnedSkillPaths()
	for _, dir := range kind.SyncedSkillDirs() {
		var entries []*SkillsEntry
		for index := range archive.entries {
			entry := &archive.entries[index]
			if !within(entry.Path, dir) {
				continue
			}
			if slices.ContainsFunc(harnessOwned, func(owned string) bool { return within(entry.Path, owned) }) {
				continue
			}
			entries = append(entries, entry)
		}
		var kept []string
		for _, owned := range harnessOwned {
			if name, ok := strings.CutPrefix(owned, dir+"/"); ok {
				kept = append(kept, name)
			}
		}
		if err := installTree(home, dir, entries, kept); err != nil {
			return fmt.Errorf("install skills into %s: %w", filepath.Join(home, dir), err)
		}
	}
	return nil
}

// within is whether a /-separated path is directory or lies beneath it.
func within(path, directory string) bool {
	rest, ok := strings.CutPrefix(path, directory)
	return ok && (rest == "" || strings.HasPrefix(rest, "/"))
}

// installTree swaps entries in as the tree at dir, carrying the destination's
// kept children (names directly under dir) into the new tree as they are.
func installTree(home string, dir string, entries []*SkillsEntry, kept []string) error {
	destination := filepath.Join(home, dir)
	incoming := filepath.Join(home, dir+".hel-incoming")
	retired := filepath.Join(home, dir+".hel-retired")
	if metadata, err := os.Lstat(destination); err == nil && metadata.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("skills destination %s is a symbolic link", destination)
	}
	for _, path := range []string{incoming, retired} {
		switch outcome, err := RemoveDirAll(path); {
		case err != nil:
			slog.Warn("could not remove stale skills staging tree", "path", path, "error", err)
		case outcome.IsLeftovers():
			slog.Warn("could not empty stale skills staging tree; the next sync will retry", "path", outcome.LeftoversPath)
		}
	}
	var present []string
	for _, name := range kept {
		if _, err := os.Lstat(filepath.Join(destination, name)); err == nil {
			present = append(present, name)
		}
	}
	kept = present
	for _, entry := range entries {
		relative, ok := strings.CutPrefix(entry.Path, dir+"/")
		if !ok {
			return errors.New("skills entry escaped its synced directory")
		}
		target := filepath.Join(incoming, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(target), 0o777); err != nil {
			return err
		}
		if err := os.WriteFile(target, entry.Bytes, 0o666); err != nil {
			return err
		}
	}
	if len(kept) != 0 {
		if err := os.MkdirAll(incoming, 0o777); err != nil {
			return err
		}
	}
	if _, err := os.Stat(destination); err == nil {
		if err := os.Rename(destination, retired); err != nil {
			return err
		}
	}
	if len(entries) == 0 && len(kept) == 0 {
		switch outcome, err := RemoveDirAll(retired); {
		case err != nil:
			slog.Warn("could not remove retired skills tree", "path", retired, "error", err)
		case outcome.IsLeftovers():
			slog.Warn("could not empty retired skills tree; the next sync will retry", "path", outcome.LeftoversPath)
		}
		return nil
	}
	swapped := moveChildren(retired, incoming, kept)
	if swapped == nil {
		if err := os.Rename(incoming, destination); err != nil {
			if returnError := moveChildren(incoming, retired, kept); returnError != nil {
				slog.Error("could not return the harness's own skills to the previous tree after a failed swap",
					"retired", retired, "error", returnError.Error())
			}
			swapped = err
		}
	}
	if swapped != nil {
		// Restore the previous tree so a failed swap never strands a session
		// without skills it had before.
		if restoreError := os.Rename(retired, destination); restoreError != nil {
			slog.Error("could not restore the previous skills tree after a failed swap",
				"destination", destination, "error", restoreError)
			return fmt.Errorf("swap refreshed skills tree into place; restoring the previous tree also failed: %v: %w", restoreError, swapped)
		}
		return fmt.Errorf("swap refreshed skills tree into place: %w", swapped)
	}
	switch outcome, err := RemoveDirAll(retired); {
	case err != nil:
		slog.Warn("could not remove retired skills tree after a successful swap", "path", retired, "error", err)
	case outcome.IsLeftovers():
		slog.Warn("could not empty retired skills tree after a successful swap; the next sync will retry", "path", outcome.LeftoversPath)
	}
	return nil
}

// moveChildren moves the named children of from into to. A failure moves the
// children already moved back, so the harness's own directories stay in one
// tree.
func moveChildren(from, to string, names []string) error {
	for index, name := range names {
		if err := os.Rename(filepath.Join(from, name), filepath.Join(to, name)); err != nil {
			for _, moved := range names[:index] {
				if backError := os.Rename(filepath.Join(to, moved), filepath.Join(from, moved)); backError != nil {
					slog.Error("could not move a harness-owned skills directory back",
						"path", filepath.Join(to, moved), "error", backError)
				}
			}
			return fmt.Errorf("move %s to %s: %w", filepath.Join(from, name), filepath.Join(to, name), err)
		}
	}
	return nil
}

func validateArchivePath(path string) error {
	if path == "" {
		return errors.New("skills archive entry has an empty path")
	}
	if strings.Contains(path, "\\") {
		return fmt.Errorf("skills archive path %s uses backslash separators", rustDebugString(path))
	}
	// Validate the raw string rather than cleaned path components, which
	// would silently normalize away `.` and repeated separators.
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." || strings.Contains(segment, "\x00") {
			return fmt.Errorf("skills archive path %s is not a safe relative path", rustDebugString(path))
		}
	}
	if filepath.IsAbs(path) {
		return fmt.Errorf("skills archive path %s is not a safe relative path", rustDebugString(path))
	}
	return nil
}

// cursor is a byte cursor with checked bounds so decode failures are errors,
// not panics.
type cursor struct {
	data []byte
}

func (c *cursor) take(count int) ([]byte, error) {
	if count < 0 || len(c.data) < count {
		return nil, errors.New("skills archive is truncated")
	}
	taken := c.data[:count]
	c.data = c.data[count:]
	return taken, nil
}

func (c *cursor) u32() (uint32, error) {
	b, err := c.take(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (c *cursor) u64() (uint64, error) {
	b, err := c.take(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

func (c *cursor) rest() []byte { return c.data }

// sortSkillsEntries sorts entries by path, stably, as Rust's sort_by does.
func sortSkillsEntries(entries []SkillsEntry) {
	slices.SortStableFunc(entries, func(left, right SkillsEntry) int {
		return strings.Compare(left.Path, right.Path)
	})
}

// skillsUTF8Error is Rust's std::str::Utf8Error for invalid text, rendered
// as its Display; nil for valid UTF-8.
func skillsUTF8Error(text []byte) error {
	index := 0
	for index < len(text) {
		first := text[index]
		if first < 0x80 {
			index++
			continue
		}
		width := 0
		switch {
		case first >= 0xC2 && first <= 0xDF:
			width = 2
		case first >= 0xE0 && first <= 0xEF:
			width = 3
		case first >= 0xF0 && first <= 0xF4:
			width = 4
		}
		if width == 0 {
			return fmt.Errorf("invalid utf-8 sequence of 1 bytes from index %d", index)
		}
		low, high := byte(0x80), byte(0xBF)
		switch first {
		case 0xE0:
			low = 0xA0
		case 0xED:
			high = 0x9F
		case 0xF0:
			low = 0x90
		case 0xF4:
			high = 0x8F
		}
		for offset := 1; offset < width; offset++ {
			if index+offset >= len(text) {
				return fmt.Errorf("incomplete utf-8 byte sequence from index %d", index)
			}
			next := text[index+offset]
			if offset == 1 && (next < low || next > high) || offset > 1 && (next < 0x80 || next > 0xBF) {
				return fmt.Errorf("invalid utf-8 sequence of %d bytes from index %d", offset, index)
			}
		}
		index += width
	}
	return nil
}
