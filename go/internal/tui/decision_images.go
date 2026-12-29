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

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type DecisionImageRequest struct {
	SessionID, DecisionID, ArtifactID string
	Context                           context.Context
}

type decisionImage struct {
	request DecisionImageRequest
	cancel  context.CancelFunc
	pixels  image.Image
	err     error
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
	// frame counts drawn frames, so a failed preview is retried once when
	// its card becomes active again, never while it stays active.
	frame uint64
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
	s.queued = slices.DeleteFunc(s.queued, func(r DecisionImageRequest) bool { return r.Context.Err() != nil })
}

func readyArtifact(card *core.DecisionCard, id string) (string, bool) {
	for _, a := range card.Artifacts {
		if a.Status == core.DecisionArtifactStatusReady && (id == "" || id == a.ArtifactID) {
			return a.ArtifactID, true
		}
	}
	return "", false
}

func (s *decisionImages) prepare(card *core.DecisionCard, active bool) []*decisionImage {
	var previews []*decisionImage
	for _, a := range card.Artifacts {
		if a.Status != core.DecisionArtifactStatusReady {
			continue
		}
		key := decisionImageKey{card.DecisionID, a.ArtifactID}
		entry := s.entries[key]
		if entry != nil && active {
			if entry.err != nil && entry.shown+1 < s.frame {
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
			ctx, cancel := context.WithCancel(context.Background())
			req := DecisionImageRequest{card.SessionID, card.DecisionID, a.ArtifactID, ctx}
			entry = &decisionImage{request: req, cancel: cancel, shown: s.frame}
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

// TakeDecisionImageRequests runs once after every drawn frame.
func (d *DashboardState) TakeDecisionImageRequests() []DecisionImageRequest {
	s := &d.notifications.decisions.images
	s.frame++
	requests := s.queued
	s.queued = nil
	return requests
}

func (d *DashboardState) CancelDecisionImages() {
	d.notifications.decisions.images.prune(publishedDecisions{})
}

type DecisionImageClient interface {
	DecisionArtifact(context.Context, string, string, string) ([]byte, string, error)
}

func (r DecisionImageRequest) Load(api DecisionImageClient) (image.Image, error) {
	data, _, err := api.DecisionArtifact(r.Context, r.SessionID, r.DecisionID, r.ArtifactID)
	if err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}

func (d *DashboardState) ApplyDecisionImage(req DecisionImageRequest, pixels image.Image, err error) {
	entries := d.notifications.decisions.images.entries
	if entry := entries[req.key()]; entry != nil && entry.request.Context == req.Context {
		entry.cancel()
		entries[req.key()] = &decisionImage{request: req, cancel: entry.cancel, pixels: pixels, err: err, shown: entry.shown}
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

func (r *decisionRows) preview(images ...image.Image) {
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
		b := img.Bounds()
		if b.Dx() <= 0 || b.Dy() <= 0 {
			continue
		}
		w := max(1, min(column, 2*height*b.Dx()/b.Dy()))
		h := max(1, min(height, (w*b.Dy()+b.Dx())/(2*b.Dx())))
		for y := range h {
			if start+y == len(r.rows) {
				r.blank()
			}
			line := &r.rows[start+y]
			line.strips = append(line.strips, decisionStrip{img, i * (column + 1), w, h, y})
		}
	}
}
