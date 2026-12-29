package tui

import (
	"bytes"
	"context"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"slices"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"
	"golang.org/x/image/draw"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type DecisionImageRequest struct {
	SessionID, DecisionID, ArtifactID string
	Context                           context.Context
	// Width and Height are the most pixels the card can draw: the zoomed
	// preview in the current pane. Load keeps no more than that.
	Width, Height int
	decode        *async.Semaphore
}

type decisionImage struct {
	request DecisionImageRequest
	cancel  context.CancelFunc
	pixels  image.Image
	err     error
	// native is the artifact's size, which the card's shape follows, so a
	// rounded thumbnail never changes its height. Zero when unknown.
	native image.Point
	// shown is the last frame that drew the card as active. Only the UI loop
	// updates it, and drawing never reads it.
	shown uint64
}

// The UI owns all entries. A worker receives just a request and returns
// immutable pixels. Replacing an entry invalidates retained card layouts.
type decisionImages struct {
	entries map[decisionImageKey]*decisionImage
	queued  []DecisionImageRequest
	zoom    string
	// zoomButton is the button focused when z zoomed the card. While it
	// stays focused the view follows the image, not the button.
	zoomButton SurfaceControlDecision
	// reveal is a zoomed card whose image the next layout scrolls to.
	reveal string
	// frame counts drawn frames, so a failed preview is fetched once more
	// when its card becomes active again, never while it stays active.
	frame uint64
	// decode lets one image load at a time. A decoded raster can reach the
	// decoded-pixel bound of client/image.go (maxDecodedBytes, 256 MiB)
	// before it is reduced to the pane, so one at a time keeps the
	// dashboard's peak at one such bound, as the daemon's copier does
	// (daemon_decision_artifacts.go).
	decode *async.Semaphore
}

// zoomHoldsView reports a card zoomed from the button still focused, whose
// view stays on the image instead of revealing the button.
func (d *DashboardState) zoomHoldsView(decisionID string) bool {
	s := &d.notifications.decisions.images
	return decisionID != "" && s.zoom == decisionID && s.zoomButton == d.notifications.decisions.button
}

// takeReveal reports, once, that z asked to show this card's image.
func (s *decisionImages) takeReveal(decisionID string) bool {
	if decisionID == "" || s.reveal != decisionID {
		return false
	}
	s.reveal = ""
	return true
}

// fitPreviewSize is the largest size with the source's aspect ratio that
// fits in maxW by maxH, never larger than the source.
func fitPreviewSize(srcW, srcH, maxW, maxH int) (int, int) {
	if srcW <= 0 || srcH <= 0 {
		return 0, 0
	}
	maxW, maxH = max(1, maxW), max(1, maxH)
	if srcW <= maxW && srcH <= maxH {
		return srcW, srcH
	}
	w, h := int64(maxW), int64(srcH)*int64(maxW)/int64(srcW)
	if h > int64(maxH) {
		w, h = int64(srcW)*int64(maxH)/int64(srcH), int64(maxH)
	}
	return max(1, int(w)), max(1, int(h))
}

// aspect is the size the card's shape follows.
func (e *decisionImage) aspect() image.Point {
	if e.native.X > 0 && e.native.Y > 0 {
		return e.native
	}
	return e.pixels.Bounds().Size()
}

// needsLarger reports a pane that can draw more of the image than the
// entry's request asked for. It compares requests, not results, so a new
// request at this size never needs another, whatever the image decodes to.
func (e *decisionImage) needsLarger(maxW, maxH int) bool {
	maxW, maxH = max(1, maxW), max(1, maxH)
	if e.native.X <= 0 || e.native.Y <= 0 {
		return maxW > e.request.Width || maxH > e.request.Height
	}
	wantW, wantH := fitPreviewSize(e.native.X, e.native.Y, maxW, maxH)
	gotW, gotH := fitPreviewSize(e.native.X, e.native.Y, e.request.Width, e.request.Height)
	return wantW > gotW || wantH > gotH
}

// An artifact ID is unique only within its card.
type decisionImageKey struct{ decisionID, artifactID string }

func (r DecisionImageRequest) key() decisionImageKey {
	return decisionImageKey{r.DecisionID, r.ArtifactID}
}

func (s *decisionImages) prune(cards publishedDecisions) {
	if cards.byID[s.zoom] == nil {
		s.zoom = ""
	}
	for key, entry := range s.entries {
		if card := cards.byID[key.decisionID]; card != nil {
			if _, ok := readyArtifact(card, key.artifactID); ok {
				continue
			}
		}
		entry.cancel()
		delete(s.entries, key)
	}
}

func readyArtifact(card *core.DecisionCard, id string) (string, bool) {
	for _, a := range card.Artifacts {
		if a.Status == core.DecisionArtifactStatusReady && (id == "" || id == a.ArtifactID) {
			return a.ArtifactID, true
		}
	}
	return "", false
}

// prepare returns the card's previews and queues a fetch for each ready
// image the active card lacks. maxW by maxH is the most pixels it can draw.
func (s *decisionImages) prepare(card *core.DecisionCard, active bool, maxW, maxH int) []*decisionImage {
	var previews []*decisionImage
	for _, a := range card.Artifacts {
		if a.Status != core.DecisionArtifactStatusReady {
			continue
		}
		key := decisionImageKey{card.DecisionID, a.ArtifactID}
		entry := s.entries[key]
		if entry != nil && active {
			if entry.err != nil && entry.shown+1 < s.frame || entry.err == nil && entry.needsLarger(maxW, maxH) {
				entry.cancel()
				delete(s.entries, key)
				entry = nil
			} else {
				entry.shown = s.frame
			}
		}
		if entry == nil && active {
			if s.entries == nil {
				s.entries = make(map[decisionImageKey]*decisionImage)
			}
			if s.decode == nil {
				s.decode = async.NewSemaphore(1)
			}
			ctx, cancel := context.WithCancel(context.Background())
			req := DecisionImageRequest{
				SessionID: card.SessionID, DecisionID: card.DecisionID, ArtifactID: a.ArtifactID, Context: ctx,
				Width: max(1, maxW), Height: max(1, maxH), decode: s.decode,
			}
			entry = &decisionImage{request: req, cancel: cancel, native: image.Pt(a.Width, a.Height), shown: s.frame}
			s.entries[key] = entry
			s.queued = append(s.queued, req)
		}
		if entry != nil {
			previews = append(previews, entry)
		}
	}
	return previews
}

// clearFailed drops the card's failed previews, so the next frame fetches
// them again. It reports whether there were any.
func (s *decisionImages) clearFailed(decisionID string) bool {
	cleared := false
	for key, entry := range s.entries {
		if key.decisionID == decisionID && entry.err != nil {
			delete(s.entries, key)
			cleared = true
		}
	}
	return cleared
}

// TakeDecisionImageRequests runs once after every drawn frame. It returns
// the requests still wanted: a closed card or a larger pane cancels one.
func (d *DashboardState) TakeDecisionImageRequests() []DecisionImageRequest {
	s := &d.notifications.decisions.images
	s.frame++
	requests := slices.DeleteFunc(s.queued, func(r DecisionImageRequest) bool { return r.Context.Err() != nil })
	s.queued = nil
	return requests
}

func (d *DashboardState) CancelDecisionImages() {
	d.notifications.decisions.images.prune(publishedDecisions{})
}

type DecisionImageClient interface {
	DecisionArtifact(context.Context, string, string, string) ([]byte, string, error)
}

// Load fetches one image, then decodes and reduces it while holding the
// decode permit, so its raster never overlaps another load's. The fetch
// holds nothing: its bytes are at most core.MaxImageBytes.
func (r DecisionImageRequest) Load(api DecisionImageClient) (image.Image, error) {
	data, _, err := api.DecisionArtifact(r.Context, r.SessionID, r.DecisionID, r.ArtifactID)
	if err != nil {
		return nil, err
	}
	if r.decode != nil {
		permit, err := r.decode.Acquire(r.Context)
		if err != nil {
			return nil, err
		}
		defer permit.Release()
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	// A closed card or a larger pane replaced this request while it decoded.
	if err := r.Context.Err(); err != nil {
		return nil, err
	}
	// Keep only what the card can draw; the full raster is dropped here.
	b := img.Bounds()
	w, h := fitPreviewSize(b.Dx(), b.Dy(), r.Width, r.Height)
	if w >= b.Dx() && h >= b.Dy() {
		return img, nil
	}
	small := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.NearestNeighbor.Scale(small, small.Bounds(), img, b, draw.Src, nil)
	return small, nil
}

func (d *DashboardState) ApplyDecisionImage(req DecisionImageRequest, pixels image.Image, err error) {
	entries := d.notifications.decisions.images.entries
	if entry := entries[req.key()]; entry != nil && entry.request.Context == req.Context {
		entry.cancel()
		entries[req.key()] = &decisionImage{request: req, cancel: entry.cancel, pixels: pixels, err: err, native: entry.native, shown: entry.shown}
	}
}

func decisionImageURL(viewer, decision, artifact string) string {
	base, _, _ := strings.Cut(viewer, "#")
	return base + "#priority/decision:" + url.PathEscape(decision) + "/" + url.PathEscape(artifact) + "/fit"
}

type decisionStrip struct {
	pixels                   image.Image
	offset, width, height, y int
}

func (s decisionStrip) draw(buf *uv.Buffer, row uv.Rectangle) {
	b := s.pixels.Bounds()
	for x := 0; x < min(s.width, row.Dx()-s.offset); x++ {
		sample := func(y int) color.Color {
			return color.RGBAModel.Convert(s.pixels.At(b.Min.X+x*b.Dx()/s.width, b.Min.Y+y*b.Dy()/(2*s.height)))
		}
		cell := uv.EmptyCell
		cell.Content = "▀"
		cell.Style.Fg, cell.Style.Bg = sample(2*s.y), sample(2*s.y+1)
		buf.SetCell(row.Min.X+s.offset+x, row.Min.Y, &cell)
	}
}

func (r *decisionRows) preview(images ...*decisionImage) {
	width, height := r.width, r.height
	if !r.zoom {
		if len(images) == 1 {
			width /= 2
		}
		height /= 3
	}
	width, height = max(1, width), max(1, height)
	column := max(1, (width-len(images)+1)/len(images))
	start := len(r.rows)
	for i, img := range images {
		b := img.aspect()
		if b.X <= 0 || b.Y <= 0 {
			continue
		}
		w := max(1, min(column, 2*height*b.X/b.Y))
		h := max(1, min(height, (w*b.Y+b.X)/(2*b.X)))
		for y := range h {
			if start+y == len(r.rows) {
				r.blank()
			}
			line := &r.rows[start+y]
			line.strips = append(line.strips, decisionStrip{img.pixels, i * (column + 1), w, h, y})
		}
	}
}
