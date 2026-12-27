// Port of mj-targets/src/target_storage.rs.
//
// The one owner of "is this filesystem on a target full".
//
// The daemon's capacity service measures, on its usual cadence, each
// filesystem Mjolnir writes to on each host: worker roots, staged profile
// homes, project directories and managed clones, caches, container storage
// and `/tmp`, one record per filesystem. A target command that fails with
// "No space left on device" marks the filesystem of the path it names, or,
// when it names none, holds every filesystem of the connection that ran it until
// that connection's next measurement says which one is full. Everything else asks this
// board: a write checks the filesystem it lands on, recovery waits on the
// filesystem it needs, and the runtime feed, API and web viewer publish
// what it says.
//
// Hosts are named the way package core's storage helpers name them: `local`
// for the daemon's machine, otherwise the SSH host without its user. An SSH
// host can be reached by several connections (core.StorageConnectionOf), each with its
// own home, disk quota and holds, so the board keeps one entry per host and
// connection and never reads one connection's measurement for another.
//
// Name collisions: the private Board type is board beside the
// currentBoard function (Rust: board()).

package targets

import (
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// noSpaceHoldSeconds: a failed write keeps its filesystem full until a
// measurement taken this long after it says otherwise. A probe already in
// flight when the write failed may describe the disk from before the
// failure.
const noSpaceHoldSeconds uint64 = 15

// noSpaceFailure is a failed write: when it failed (epoch seconds) and what
// it said.
type noSpaceFailure struct {
	at     uint64
	detail string
}

// connectionEntry is what the board knows of one connection on one host. It alone owns
// that connection's home, measurement and holds.
type connectionEntry struct {
	home        *string
	filesystems []core.FilesystemSpace
	// sampledAt is when the connection was last measured (epoch seconds); nil
	// before the first sample, as for an entry that holds only a failure.
	sampledAt *uint64
	// noSpace is failures attributed to one filesystem, by mount point.
	noSpace map[string]noSpaceFailure
	// unattributed is a failure that named no path this board could place.
	unattributed *noSpaceFailure
}

func (e *connectionEntry) view(host, connection string) core.TargetStorageView {
	var unattributed *string
	if e.unattributed != nil {
		detail := e.unattributed.detail
		unattributed = &detail
	}
	var sampledAt *uint64
	if e.sampledAt != nil {
		sampled := *e.sampledAt
		sampledAt = &sampled
	}
	view := core.TargetStorageViewEvaluate(host, e.home, e.filesystems, sampledAt,
		func(space *core.FilesystemSpace) *string {
			failure, ok := e.noSpace[space.Mount]
			if !ok {
				return nil
			}
			detail := failure.detail
			return &detail
		}, unattributed)
	view.Connection = connection
	return view
}

// measuredSince reports whether the connection was measured noSpaceHoldSeconds
// after at, so its reading says what its disk holds since a write failed.
func (e *connectionEntry) measuredSince(at uint64) bool {
	return e.sampledAt != nil && *e.sampledAt >= core.SaturatingAddUint64(at, noSpaceHoldSeconds)
}

// clearMeasuredHolds drops the failures the latest measurement is later than.
func (e *connectionEntry) clearMeasuredHolds() {
	for mount, failure := range e.noSpace {
		if e.measuredSince(failure.at) {
			delete(e.noSpace, mount)
		}
	}
	if e.unattributed != nil && e.measuredSince(e.unattributed.at) {
		e.unattributed = nil
	}
}

type board struct {
	hostsMu sync.Mutex
	// hosts is each host's entries by connection.
	hosts map[string]map[string]*connectionEntry
	// publication is guarded by publicationMu; nil until a reader asks.
	publicationMu sync.Mutex
	publication   *core.SharedSnapshot[[]core.TargetStorageView]
	refreshMu     sync.Mutex
	// refresh is where the capacity service hears of full hosts, once attached.
	refresh *FullHostReports
	// generation advances whenever a connection's view changes, ignoring when it
	// was sampled: a filesystem's verdict or free space, a home, or which
	// connections the host has. generationMu makes each advance one read-modify-write (Rust:
	// watch::Sender::send_modify).
	generationMu sync.Mutex
	generation   *async.WatchCell[uint64]
}

func newBoard() *board {
	return &board{hosts: map[string]map[string]*connectionEntry{}, generation: async.NewWatchCell[uint64](0)}
}

func (b *board) changed() {
	b.generationMu.Lock()
	defer b.generationMu.Unlock()
	b.generation.SendReplace(b.generation.Borrow() + 1)
}

func (b *board) requestRefresh(host string) {
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()
	if b.refresh != nil {
		b.refresh.Add(host)
	}
}

// FullHostReports holds the hosts whose disk was reported full since the
// capacity poller last took them. It is a set, so reports from two hosts are
// both kept and a host that keeps failing takes one entry.
type FullHostReports struct {
	mu    sync.Mutex
	hosts map[string]struct{}
	// ready holds a token while hosts may have entries.
	ready chan struct{}
}

// NewFullHostReports is an empty set of reports.
func NewFullHostReports() *FullHostReports {
	return &FullHostReports{hosts: map[string]struct{}{}, ready: make(chan struct{}, 1)}
}

// Add reports host, named as the board names it. It never waits for the
// reader.
func (r *FullHostReports) Add(host string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hosts[host] = struct{}{}
	select {
	case r.ready <- struct{}{}:
	default:
	}
}

// Ready receives once after hosts were added; the reader then calls Take.
func (r *FullHostReports) Ready() <-chan struct{} { return r.ready }

// Take empties the set and returns what it held. A host added between Ready
// and Take is returned now, and the next Take can then be empty.
func (r *FullHostReports) Take() map[string]struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	hosts := r.hosts
	r.hosts = map[string]struct{}{}
	return hosts
}

var (
	boardsMu sync.Mutex
	// boards is one board per data directory, so isolated tests in one
	// process do not share hosts. A daemon has exactly one.
	boards = map[string]*board{}
)

// currentBoard is the board of this process's data directory (Rust:
// board()).
func currentBoard() *board {
	boardsMu.Lock()
	defer boardsMu.Unlock()
	key := core.CurrentDataLayout().Root()
	b, ok := boards[key]
	if !ok {
		b = newBoard()
		boards[key] = b
	}
	return b
}

func nowEpochSeconds() uint64 {
	seconds := time.Now().Unix()
	if seconds < 0 {
		return 0
	}
	return uint64(seconds)
}

// InstallNoSpaceObserver makes this process the owner that executors report
// full disks to.
func InstallNoSpaceObserver() {
	core.SetNoSpaceObserver(func(host, connection string, path *string, detail string) {
		ObserveNoSpaceAt(host, connection, path, detail, nowEpochSeconds())
	})
}

// AttachRefresh lets a no-space observation ask the capacity service for a
// new reading of the host it names, until detach is called.
func AttachRefresh(refresh *FullHostReports) (detach func()) {
	b := currentBoard()
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()
	b.refresh = refresh
	return func() {
		b.refreshMu.Lock()
		defer b.refreshMu.Unlock()
		// A service that attached later stays attached.
		if b.refresh == refresh {
			b.refresh = nil
		}
	}
}

// RecordSamples installs a measurement that is every connection of the hosts it
// samples. Each sample replaces its connection's reading and supersedes the
// full-disk failures it was taken after; a sampled host keeps no other connection.
func RecordSamples(samples []core.HostStorageSample, sampledAt uint64) {
	var plan []hostConnections
	for index := range samples {
		sample := &samples[index]
		at := slices.IndexFunc(plan, func(known hostConnections) bool { return known.host == sample.Host })
		if at < 0 {
			plan = append(plan, hostConnections{host: sample.Host})
			at = len(plan) - 1
		}
		if !slices.Contains(plan[at].connections, sample.Connection) {
			plan[at].connections = append(plan[at].connections, sample.Connection)
		}
	}
	recordHosts(plan, samples, sampledAt)
}

// RecordSourceSamples installs what connections, every connection that measures host,
// measured of it: one sample from each that answered. Each replaces the
// reading its connection took earlier, and supersedes the full-disk failures
// that connection holds it was taken after. The host keeps the reading of a connection
// that did not answer, and drops that of one connections no longer lists, even
// when none answered.
func RecordSourceSamples(host string, connections []string, samples []core.HostStorageSample, sampledAt uint64) {
	// Never nil: an empty list drops every connection.
	recordHosts([]hostConnections{{host: host, connections: append([]string{}, connections...)}}, samples, sampledAt)
}

// hostConnections is a host and the connections that measure it.
type hostConnections struct {
	host        string
	connections []string
}

// recordHosts installs samples over each host's connections.
func recordHosts(plan []hostConnections, samples []core.HostStorageSample, sampledAt uint64) {
	b := currentBoard()
	changed, touched := false, false
	func() {
		b.hostsMu.Lock()
		defer b.hostsMu.Unlock()
		for _, host := range plan {
			entries, known := b.hosts[host.host]
			answers := map[string]*core.HostStorageSample{}
			for index := range samples {
				sample := &samples[index]
				if sample.Host == host.host && slices.Contains(host.connections, sample.Connection) {
					answers[sample.Connection] = sample
				}
			}
			dropped := slices.ContainsFunc(slices.Collect(maps.Keys(entries)), func(connection string) bool { return !slices.Contains(host.connections, connection) })
			if !known && len(answers) == 0 || len(answers) == 0 && !dropped {
				// No connection answered or left.
				continue
			}
			before := b.hostViewsLocked(host.host)
			touched = true
			if entries == nil {
				entries = map[string]*connectionEntry{}
				b.hosts[host.host] = entries
			}
			for connection := range entries {
				if !slices.Contains(host.connections, connection) {
					delete(entries, connection)
				}
			}
			for connection, sample := range answers {
				entry, ok := entries[connection]
				if !ok {
					entry = &connectionEntry{noSpace: map[string]noSpaceFailure{}}
					entries[connection] = entry
				}
				// A sample that names no home keeps the one the connection reported.
				if sample.Home != nil {
					home := *sample.Home
					entry.home = &home
				}
				entry.filesystems = storageCloneFilesystems(sample.Filesystems)
				measured := sampledAt
				entry.sampledAt = &measured
				entry.clearMeasuredHolds()
			}
			if len(entries) == 0 {
				delete(b.hosts, host.host)
			}
			if !reflect.DeepEqual(before, b.hostViewsLocked(host.host)) {
				changed = true
			}
		}
		if touched {
			b.publicationMu.Lock()
			b.publication = nil
			b.publicationMu.Unlock()
		}
	}()
	if changed {
		b.changed()
	}
}

// hostViewsLocked is the verdict-relevant views of host's connections, without
// when they were sampled, for noticing a change. The caller holds hostsMu.
func (b *board) hostViewsLocked(host string) []core.TargetStorageView {
	views := b.connectionViewsLocked(host)
	for index := range views {
		views[index].SampledAtEpochSeconds = nil
	}
	return views
}

// connectionViewsLocked is one view for each connection of host, in connection order. The
// caller holds hostsMu.
func (b *board) connectionViewsLocked(host string) []core.TargetStorageView {
	entries := b.hosts[host]
	connections := slices.Sorted(maps.Keys(entries))
	views := make([]core.TargetStorageView, 0, len(connections))
	for _, connection := range connections {
		views = append(views, entries[connection].view(host, connection))
	}
	return views
}

// entryFor is the entry a write through (host, connection) lands on, chosen the
// way every reader chooses (core.StorageViewFor), and whether the board has
// one. Without it, the returned entry is a new one for (host, connection) that the
// caller may add with attach. The caller holds hostsMu.
func (b *board) entryFor(host, connection string) (entry *connectionEntry, attach func()) {
	if picked := core.StorageViewFor(b.connectionViewsLocked(host), host, connection); picked != nil {
		return b.hosts[host][picked.Connection], func() {}
	}
	entry = &connectionEntry{noSpace: map[string]noSpaceFailure{}}
	return entry, func() {
		if b.hosts[host] == nil {
			b.hosts[host] = map[string]*connectionEntry{}
		}
		b.hosts[host][connection] = entry
	}
}

// storageCloneFilesystems is an owned copy of a measurement's filesystems.
func storageCloneFilesystems(filesystems []core.FilesystemSpace) []core.FilesystemSpace {
	if filesystems == nil {
		return nil
	}
	cloned := make([]core.FilesystemSpace, len(filesystems))
	for i, space := range filesystems {
		space.Paths = slices.Clone(space.Paths)
		cloned[i] = space
	}
	return cloned
}

// ObserveNoSpace: a write on host through connection failed because a disk is
// full. The filesystem of the path the failure names is marked; a failure
// that names no path holds the whole connection until the measurement it asks for.
func ObserveNoSpace(host, connection string, detail string) {
	path, ok := core.NoSpacePath(detail)
	var named *string
	if ok {
		named = &path
	}
	ObserveNoSpaceAt(host, connection, named, detail, nowEpochSeconds())
}

// ObserveNoSpaceAt: a write to path on host through connection failed for lack of
// space at at (epoch seconds). A measurement taken after that already says
// what the disk holds now, so an old failure, such as a dead worker's exit
// record, does not override it.
func ObserveNoSpaceAt(host, connection string, path *string, detail string, at uint64) {
	var paths []string
	if path != nil {
		paths = []string{*path}
	}
	ObserveNoSpaceOn(host, connection, paths, detail, at)
}

// ObserveNoSpaceOn: a write to one of paths on host through connection failed for
// lack of space at at, and the failure does not say which: every filesystem
// they land on is held until a later measurement of that connection. When none of
// them is placed, the whole connection is.
func ObserveNoSpaceOn(host, connection string, paths []string, detail string, at uint64) {
	b := currentBoard()
	superseded, changed := func() (bool, bool) {
		b.hostsMu.Lock()
		defer b.hostsMu.Unlock()
		entry, attach := b.entryFor(host, connection)
		if entry.measuredSince(at) {
			// A sample of the connection taken after the failure already says
			// what its disk holds.
			return true, false
		}
		before := b.hostViewsLocked(host)
		view := entry.view(host, connection)
		mounts := map[string]struct{}{}
		for _, path := range paths {
			if filesystem := view.FilesystemFor(path); filesystem != nil {
				mounts[filesystem.Mount] = struct{}{}
			}
		}
		attach()
		if len(mounts) == 0 {
			entry.unattributed = &noSpaceFailure{at: at, detail: detail}
		}
		for mount := range mounts {
			entry.noSpace[mount] = noSpaceFailure{at: at, detail: detail}
		}
		changed := !reflect.DeepEqual(before, b.hostViewsLocked(host))
		b.publicationMu.Lock()
		b.publication = nil
		b.publicationMu.Unlock()
		return false, changed
	}()
	if superseded {
		slog.Debug("a later measurement supersedes this full-disk failure", "host", host, "connection", connection, "detail", detail)
		return
	}
	slog.Warn("a write failed because the target's disk is full", "host", host, "connection", connection, "paths", paths, "detail", detail)
	if changed {
		b.changed()
	}
	b.requestRefresh(host)
}

// View is what the board says about connection on host, if it has heard anything
// that applies to it (core.StorageViewFor).
func View(host, connection string) (core.TargetStorageView, bool) {
	b := currentBoard()
	b.hostsMu.Lock()
	defer b.hostsMu.Unlock()
	view := core.StorageViewFor(b.connectionViewsLocked(host), host, connection)
	if view == nil {
		return core.TargetStorageView{}, false
	}
	return *view, true
}

// Views is every host and connection the board knows, for publication.
func Views() []core.TargetStorageView {
	return ViewsSnapshot().IntoInner()
}

// ViewsSnapshot: readers share the board's publication until a measurement
// or disk failure changes it. Both replacement and reads hold the host lock.
// There is one view per host and connection, ordered by host then connection.
func ViewsSnapshot() core.SharedSnapshot[[]core.TargetStorageView] {
	b := currentBoard()
	b.hostsMu.Lock()
	defer b.hostsMu.Unlock()
	b.publicationMu.Lock()
	defer b.publicationMu.Unlock()
	if b.publication == nil {
		// Rust's BTreeMap iterates hosts in order.
		views := []core.TargetStorageView{}
		for _, host := range slices.Sorted(maps.Keys(b.hosts)) {
			views = append(views, b.connectionViewsLocked(host)...)
		}
		publication := core.NewSharedSnapshot(views)
		b.publication = &publication
	}
	return *b.publication
}

// Subscribe is the board's generation, which changes whenever a
// filesystem's verdict or free space changes.
func Subscribe() *async.WatchCell[uint64] {
	return currentBoard().generation
}

// StorageHost is the host a target writes to.
func StorageHost(locator *core.TargetsTargetLocator) string {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare,
		core.TargetsTargetLocatorLocalPodman,
		core.TargetsTargetLocatorLocalDocker,
		core.TargetsTargetLocatorAppleContainer:
		return core.LocalStorageHost
	default:
		return core.StorageHostOfDestination(&locator.SSH.Destination)
	}
}

// StorageConnection is the connection a target writes through (core.StorageConnectionOf):
// empty for a target on this machine.
func StorageConnection(locator *core.TargetsTargetLocator) string {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare,
		core.TargetsTargetLocatorLocalPodman,
		core.TargetsTargetLocatorLocalDocker,
		core.TargetsTargetLocatorAppleContainer:
		return ""
	default:
		return core.StorageConnectionOf(locator.SSH)
	}
}

// hostPath is where on its host a write to path on locator lands. A path
// inside a container lands in the engine's storage; Apple's runtime keeps
// its storage in a VM image this board does not measure.
func hostPath(locator *core.TargetsTargetLocator, path string) (string, bool) {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare,
		core.TargetsTargetLocatorSshHostBare:
		return path, true
	case core.TargetsTargetLocatorLocalPodman:
		return core.LocalHomePath(core.ContainerStoragePodman.Path()), true
	case core.TargetsTargetLocatorSshPodman:
		return core.ContainerStoragePodman.Path(), true
	case core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorSshDocker:
		return core.ContainerStorageDocker.Path(), true
	case core.TargetsTargetLocatorSshNitro:
		// A sandbox's disks are sparse files in the engine's state
		// directory, so a write inside the guest fills that filesystem on
		// the host.
		return core.ContainerStorageMicrovm.Path(), true
	default:
		// Apple's runtime keeps its storage in a VM disk image on whichever
		// host runs it, which this board does not measure.
		return "", false
	}
}

// EnsureRoom refuses a write of bytes (zero when the size is unknown) to
// path on locator that would leave its filesystem with less than the
// reserve. A filesystem the board has not measured is not refused: a write
// that then fails is still classified.
func EnsureRoom(locator *core.TargetsTargetLocator, path string, bytes uint64, what string) error {
	return EnsureRoomFor(locator, []string{path}, func() (uint64, error) { return bytes, nil }, what)
}

// EnsureRoomFor is EnsureRoom for a write that spans several directories,
// such as a harness install that fills its cache and the staged profile
// home. The size is measured only when a filesystem the write lands on is
// known, so an unmeasured target costs nothing.
func EnsureRoomFor(locator *core.TargetsTargetLocator, paths []string, bytes func() (uint64, error), what string) error {
	host, connection := StorageHost(locator), StorageConnection(locator)
	view, ok := View(host, connection)
	if !ok {
		return nil
	}
	var landing []string
	for _, path := range paths {
		onHost, ok := hostPath(locator, path)
		if !ok {
			continue
		}
		if view.FilesystemFor(onHost) != nil || view.UnattributedNoSpace != nil {
			landing = append(landing, onHost)
		}
	}
	if len(landing) == 0 {
		return nil
	}
	size, err := bytes()
	if err != nil {
		return err
	}
	for _, path := range landing {
		if refusal, refused := view.RefuseWrite(path, size, what); refused {
			slog.Warn("refused a write to a full filesystem", "reason", refusal, "host", host, "path", path, "bytes", size, "what", what)
			return core.RefusalPrecondition(refusal).WithCode(StorageFullCode)
		}
	}
	return nil
}

// HarnessCachePath is where the worker installs managed harnesses on a
// target: its XDG cache.
func HarnessCachePath(locator *core.TargetsTargetLocator) string {
	const harnessCache = ".cache/mjolnir/harnesses"
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		return core.LocalHomePath(harnessCache)
	}
	return harnessCache
}

// StorageFullCode is the refusal code carried by EnsureRoom refusals.
const StorageFullCode = "target_storage_full"

// IsStorageFull reports whether err is a write refused or failed because a
// disk is full.
func IsStorageFull(err error) bool {
	if refusal, ok := core.RefusalOf(err); ok {
		if code, ok := refusal.Code(); ok && code == StorageFullCode {
			return true
		}
	}
	return core.ReportsNoSpace(err.Error())
}

// FullProblem is the sentence for a full filesystem one of paths on host
// lands on when written through connection.
func FullProblem(host, connection string, paths []string) (string, bool) {
	view, ok := View(host, connection)
	if !ok {
		return "", false
	}
	return view.ProblemFor(paths)
}

// WorkerRestartProblem is the host and sentence while any filesystem a
// session's worker and harness write to is full: its worker root (journal,
// staged worker), workspace, staged profile home or `/tmp`. Recovery waits
// on exactly this, because a restart needs room on all of them.
func WorkerRestartProblem(paths *core.SessionStoragePaths) (host string, problem string, ok bool) {
	problem, ok = FullProblem(paths.Host, paths.Connection, paths.All())
	if !ok {
		return "", "", false
	}
	return paths.Host, problem, true
}

// TestStorageSample is one host with `/` holding the worker roots and
// `~/Projects` on a filesystem of its own, as on precision-3260.
func TestStorageSample(host string, rootFree uint64, projectsFree uint64) core.HostStorageSample {
	home := "/home/jonathan"
	return core.HostStorageSample{
		Host: host,
		Home: &home,
		Filesystems: []core.FilesystemSpace{
			{
				Mount:          "/",
				AvailableBytes: rootFree,
				TotalBytes:     500 << 30,
				ReservedBytes:  25 << 30,
				Paths: []string{
					"/home/jonathan/.local/share/hel/workers",
					"/home/jonathan/.local/share/hel/profiles",
					"/home/jonathan/.cache/mjolnir",
					"/tmp",
				},
				QuotaLimited: false,
			},
			{
				Mount:          "/home/jonathan/Projects",
				AvailableBytes: projectsFree,
				TotalBytes:     1000 << 30,
				ReservedBytes:  0,
				Paths:          []string{"/home/jonathan/Projects"},
				QuotaLimited:   false,
			},
		},
	}
}
