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
	"errors"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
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

// Until the first reading, keep each report's candidates together. Only
// a report with no matching candidate holds the whole connection.
type noSpaceReport struct {
	paths   []string
	failure noSpaceFailure
}

// connectionEntry is what the board knows of one connection on one host. It alone owns
// that connection's home, measurement and holds.
type connectionEntry struct {
	home        *string
	filesystems []core.FilesystemSpace
	// sampledAt is when the connection was last measured (epoch seconds); nil
	// before the first sample, as for an entry that holds only a failure.
	sampledAt *uint64
	// missed records the last actual reading for still-requested mounts
	// absent from the latest sample. Keep their rows for late failures only.
	missed map[string]uint64
	cold   []noSpaceReport
	// pending maps each unmeasured path with no known mount to its
	// latest failed write, if any.
	pending map[string]*noSpaceFailure
	// noSpace is failures attributed to one filesystem, by mount point.
	noSpace map[string]noSpaceFailure
	// unattributed is a failure that named no path this board could place.
	unattributed *noSpaceFailure
}

func (e *connectionEntry) view(host, connection string) core.TargetStorageView {
	view := e.routingView(host, connection)
	view.Filesystems = slices.DeleteFunc(view.Filesystems, func(fs core.FilesystemView) bool {
		_, missed := e.missed[fs.Mount]
		return missed && fs.NoSpaceDetail == nil
	})
	// Date the display by its oldest visible reading. The board still
	// orders incoming samples by the latest poll.
	for _, fs := range view.Filesystems {
		if last, missed := e.missed[fs.Mount]; missed {
			*view.SampledAtEpochSeconds = min(*view.SampledAtEpochSeconds, last)
		}
	}
	for path, failure := range e.pending {
		if failure != nil {
			view.HeldPaths = append(view.HeldPaths, path)
		}
	}
	slices.Sort(view.HeldPaths)
	return view
}

func (e *connectionEntry) routingView(host, connection string) core.TargetStorageView {
	latest := e.unattributed
	for i := range e.cold {
		if latest == nil || e.cold[i].failure.at >= latest.at {
			latest = &e.cold[i].failure
		}
	}
	var unattributed *string
	if latest != nil {
		unattributed = new(latest.detail)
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

func (e *connectionEntry) measuredSince(mount string, at uint64) bool {
	if e.sampledAt == nil {
		return false
	}
	measured, missed := e.missed[mount]
	if !missed {
		measured = *e.sampledAt
	}
	return measured >= core.SaturatingAddUint64(at, noSpaceHoldSeconds)
}

// observe places a whole report, whether it arrived before or after the
// first reading. A matched but superseded candidate still counts as matched.
func (e *connectionEntry) observe(view *core.TargetStorageView, paths []string, failure noSpaceFailure) bool {
	if e.sampledAt == nil {
		for i := range e.cold {
			if slices.Equal(e.cold[i].paths, paths) {
				if e.cold[i].failure.at > failure.at {
					return false
				}
				e.cold[i].failure = failure
				return true
			}
		}
		e.cold = append(e.cold, noSpaceReport{slices.Clone(paths), failure})
		return true
	}
	matched, recorded := false, false
	for _, path := range paths {
		if path == "" {
			continue
		}
		fs, missed := view.MatchStoragePath(core.NormalizeTargetPath(path, e.home), maps.Keys(e.pending))
		switch {
		case fs != nil:
			matched = true
			recorded = e.holdMount(fs.Mount, failure) || recorded
		case missed != "":
			matched = true
			if last := e.pending[missed]; last == nil || last.at <= failure.at {
				e.pending[missed] = &failure
				recorded = true
			}
		}
	}
	if !matched && !e.measuredSince("", failure.at) && (e.unattributed == nil || e.unattributed.at <= failure.at) {
		e.unattributed = &failure
		return true
	}
	return recorded
}

// Only a reading of this candidate's own filesystem can supersede it.
func (e *connectionEntry) holdMount(mount string, failure noSpaceFailure) bool {
	if e.measuredSince(mount, failure.at) || e.noSpace[mount].at > failure.at {
		return false
	}
	e.noSpace[mount] = failure
	return true
}

// carryMissedPaths separates path coverage from mount freshness. A missed
// alias keeps its exact prior binding, never a guess from a parent directory.
// A sibling on the same mount supplies fresh figures for both.
func (e *connectionEntry) carryMissedPaths(rows []core.FilesystemSpace, paths []string) ([]core.FilesystemSpace, map[string]uint64) {
	pending := make(map[string]*noSpaceFailure, len(paths))
	for _, path := range paths {
		key := core.NormalizeTargetPath(path, e.home)
		pending[key] = e.pending[key]
	}
	e.pending = pending
	fresh := make(map[string]*core.FilesystemSpace, len(rows))
	for i := range rows {
		fresh[rows[i].Mount] = &rows[i]
		for _, path := range rows[i].Paths {
			delete(pending, core.NormalizeTargetPath(path, e.home))
		}
	}
	missed := make(map[string]uint64)
	var retained []core.FilesystemSpace
	for _, previous := range e.filesystems {
		var aliases []string
		for _, path := range previous.Paths {
			key := core.NormalizeTargetPath(path, e.home)
			if _, missing := pending[key]; missing {
				aliases = append(aliases, path)
				delete(pending, key)
			}
		}
		if len(aliases) == 0 {
			continue
		}
		if current := fresh[previous.Mount]; current != nil {
			current.Paths = append(current.Paths, aliases...)
			continue
		}
		last, alreadyMissed := e.missed[previous.Mount]
		if !alreadyMissed {
			last = *e.sampledAt
		}
		missed[previous.Mount] = last
		previous.Paths = aliases
		retained = append(retained, previous)
	}
	if len(retained) != 0 {
		rows = append(retained, rows...)
	}
	return rows, missed
}

func (e *connectionEntry) record(sample *core.HostStorageSample, sampledAt uint64) {
	if e.sampledAt != nil && sampledAt < *e.sampledAt {
		return
	}
	if sample.Home != nil {
		home := *sample.Home
		e.home = &home
	}
	pending := e.pending
	rows := storageCloneFilesystems(sample.Filesystems)
	var missed map[string]uint64
	if len(sample.UnmeasuredPaths) != 0 {
		rows, missed = e.carryMissedPaths(rows, sample.UnmeasuredPaths)
	} else {
		e.pending = nil
	}
	e.filesystems, e.missed, e.sampledAt = rows, missed, &sampledAt
	if len(e.cold) != 0 {
		reports := e.cold
		e.cold = nil
		view := e.routingView(sample.Host, sample.Connection)
		for _, report := range reports {
			e.observe(&view, report.paths, report.failure)
		}
	}
	// Transfer unresolved failures only for requested paths that returned.
	// A retired path must not transfer its hold to a broader parent.
	if len(pending) != 0 {
		for _, row := range sample.Filesystems {
			for _, path := range row.Paths {
				if failure := pending[core.NormalizeTargetPath(path, e.home)]; failure != nil {
					e.holdMount(row.Mount, *failure)
				}
			}
		}
	}
	for mount, failure := range e.noSpace {
		if e.measuredSince(mount, failure.at) {
			delete(e.noSpace, mount)
		}
	}
	if e.unattributed != nil && e.measuredSince("", e.unattributed.at) {
		e.unattributed = nil
	}
}

type board struct {
	hostsMu sync.Mutex
	// hosts is each host's entries by connection.
	hosts map[string]map[string]*connectionEntry
	// measured is the keys the published probe plan measures
	// (PublishStoragePlan); nil until the first plan. Once there is a plan,
	// the board has an entry only for these keys.
	measured map[StorageKey]struct{}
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

// RecordSamples replaces each connection's reading. A partial sample keeps
// prior routes and holds for explicitly missed mounts. Only a fresh reading
// can supersede a failure on a still-requested mount after the hold interval.
// PublishStoragePlan determines which connections can accept samples, so a
// late answer for a retired probe is ignored.
func RecordSamples(samples []core.HostStorageSample, sampledAt uint64) {
	b := currentBoard()
	changed := false
	func() {
		b.hostsMu.Lock()
		defer b.hostsMu.Unlock()
		samples = slices.DeleteFunc(slices.Clone(samples), func(sample core.HostStorageSample) bool {
			return !b.measuresLocked(sample.Host, sample.Connection)
		})
		before := map[string][]core.TargetStorageView{}
		for index := range samples {
			host := samples[index].Host
			if _, seen := before[host]; !seen {
				before[host] = b.hostViewsLocked(host)
			}
		}
		for index := range samples {
			sample := &samples[index]
			entry, attach := b.entryFor(sample.Host, sample.Connection)
			attach()
			entry.record(sample, sampledAt)
		}
		for host, views := range before {
			if !reflect.DeepEqual(views, b.hostViewsLocked(host)) {
				changed = true
			}
		}
		if len(samples) != 0 {
			b.invalidatePublicationLocked()
		}
	}()
	if changed {
		b.changed()
	}
}

// StorageKey names one entry of the board: a connection to a host.
type StorageKey struct {
	Host, Connection string
}

// PublishStoragePlan is how the capacity service says which entries the board
// has: exactly the keys its published probes measure. Every other entry and
// its holds is dropped, even when no probe has answered since. A key no probe
// measures is "not measured" (View has nothing for it), whatever the reason:
// its capacity entry was removed, its fleet instance terminated, or its plan
// failed (ProbeError), where the capacity entry reports that the board cannot
// tell. Nothing could refresh such an entry's reading or clear its holds, so
// keeping them would refuse writes and hold recovery for good. The service
// publishes each plan before its probes run.
func PublishStoragePlan(keys []StorageKey) {
	b := currentBoard()
	changed := func() bool {
		b.hostsMu.Lock()
		defer b.hostsMu.Unlock()
		measured := make(map[StorageKey]struct{}, len(keys))
		for _, key := range keys {
			measured[key] = struct{}{}
		}
		b.measured = measured
		dropped := false
		for host, connections := range b.hosts {
			for connection := range connections {
				if !b.measuresLocked(host, connection) {
					delete(connections, connection)
					dropped = true
				}
			}
			if len(connections) == 0 {
				delete(b.hosts, host)
			}
		}
		if dropped {
			b.invalidatePublicationLocked()
		}
		return dropped
	}()
	if changed {
		b.changed()
	}
}

// measuresLocked is whether the published plan measures (host, connection),
// or there is no plan yet. The caller holds hostsMu.
func (b *board) measuresLocked(host, connection string) bool {
	if b.measured == nil {
		return true
	}
	_, ok := b.measured[StorageKey{host, connection}]
	return ok
}

// invalidatePublicationLocked makes the next ViewsSnapshot rebuild. The caller
// holds hostsMu.
func (b *board) invalidatePublicationLocked() {
	b.publicationMu.Lock()
	b.publication = nil
	b.publicationMu.Unlock()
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

// entryFor is the entry a write through exactly (host, connection) lands on,
// and whether the board has one. Without it, the returned entry is a new one
// for that key that the caller may add with attach. The caller holds hostsMu.
func (b *board) entryFor(host, connection string) (entry *connectionEntry, attach func()) {
	if known := b.hosts[host][connection]; known != nil {
		return known, func() {}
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
// them is placed, the whole connection is. A connection the published plan does
// not measure gets no hold, since no measurement would ever clear it: the
// failed write reports its own error.
func ObserveNoSpaceOn(host, connection string, paths []string, detail string, at uint64) {
	b := currentBoard()
	unmeasured, superseded, changed := func() (bool, bool, bool) {
		b.hostsMu.Lock()
		defer b.hostsMu.Unlock()
		if !b.measuresLocked(host, connection) {
			return true, false, false
		}
		entry, attach := b.entryFor(host, connection)
		view := entry.routingView(host, connection)
		before := b.hostViewsLocked(host)
		if !entry.observe(&view, paths, noSpaceFailure{at: at, detail: detail}) {
			return false, true, false
		}
		attach()
		changed := !reflect.DeepEqual(before, b.hostViewsLocked(host))
		b.invalidatePublicationLocked()
		return false, false, changed
	}()
	if unmeasured {
		slog.Warn("a write failed because the target's disk is full, on a connection no probe measures", "host", host, "connection", connection, "paths", paths, "detail", detail)
		return
	}
	if superseded {
		slog.Debug("a later reading or failure supersedes this full-disk failure", "host", host, "connection", connection, "detail", detail)
		return
	}
	slog.Warn("a write failed because the target's disk is full", "host", host, "connection", connection, "paths", paths, "detail", detail)
	if changed {
		b.changed()
	}
	b.requestRefresh(host)
}

// View is what the board says about exactly (host, connection), if it has
// heard anything about it. A client reads the published views with
// core.StorageViewFor, which uses the same key.
func View(host, connection string) (core.TargetStorageView, bool) {
	b := currentBoard()
	b.hostsMu.Lock()
	defer b.hostsMu.Unlock()
	entry := b.hosts[host][connection]
	if entry == nil {
		return core.TargetStorageView{}, false
	}
	return entry.view(host, connection), true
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
// inside a container lands in the engine's storage, except a Podman
// workspace kept in a host directory; Apple's runtime keeps its storage in a
// VM image this board does not measure.
func hostPath(locator *core.TargetsTargetLocator, path string) (string, bool) {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare,
		core.TargetsTargetLocatorSshHostBare:
		return path, true
	case core.TargetsTargetLocatorLocalPodman:
		if directory, ok := podmanWorkspaceHostDirectory(locator.WorkspaceStorage, path); ok {
			return directory, true
		}
		return core.LocalHomePath(core.ContainerStoragePodman.Path()), true
	case core.TargetsTargetLocatorSshPodman:
		if directory, ok := podmanWorkspaceHostDirectory(locator.WorkspaceStorage, path); ok {
			return directory, true
		}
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

// podmanWorkspaceHostDirectory is the host directory a write to path inside a
// Podman container lands in, when the session keeps its workspace in one. The
// directory is bind-mounted at the session's container workspace, which is
// core.ContainerWorkspace or a directory under it (core.ContainerWorkspaceRoot),
// and the board measures the directory itself (core.SessionStoragePathsOf).
// The locator does not name the session's own workspace, so any path under
// core.ContainerWorkspace counts; Mjolnir writes nothing there outside it.
func podmanWorkspaceHostDirectory(storage core.TargetsPodmanWorkspaceLocator, path string) (string, bool) {
	if storage.EffectiveKind() != core.TargetsPodmanWorkspaceLocatorHostPath || strings.TrimSpace(storage.Path) == "" ||
		!core.IsWithin(path, core.ContainerWorkspace) {
		return "", false
	}
	return storage.Path, true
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
		if _, known := view.WriteLanding(onHost); known {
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
			slog.Warn("refused a write to a full filesystem", "reason", errors.Unwrap(refusal), "host", host, "path", path, "bytes", size, "what", what)
			return refusal.WithCode(StorageFullCode)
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
// staged worker), workspace, staged profile home, `/tmp` or a directory it
// attaches (core.SessionStoragePaths). Recovery waits on exactly this.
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
