package extractor

import (
	"context"
	"errors"

	"github.com/adrianliechti/wingman/pkg/provider"
)

type Provider interface {
	Extract(ctx context.Context, input File, options *ExtractOptions) (*Document, error)
	ExtractCapabilities() Capabilities
}

var (
	ErrUnsupported = errors.New("unsupported type")
)

type File = provider.File

type ExtractOptions struct {
	// TextOnly lets providers skip optional layout data when only Text is used.
	TextOnly bool
}

type Document struct {
	Text string

	Pages  []Page
	Blocks []Block
}

type Page struct {
	Page int

	Unit   string
	Width  float64
	Height float64
}

type BlockState string

const (
	BlockStateNone      BlockState = ""
	BlockStateChecked   BlockState = "checked"
	BlockStateUnchecked BlockState = "unchecked"
)

type Block struct {
	Page int

	Text  string
	State BlockState

	Score   float64
	Polygon [][2]float64 // [[x1, y1], [x2, y2], [x3, y3], ...]
}

// RectanglePolygon returns the corners clockwise from the top left in page coordinates.
func RectanglePolygon(left, top, right, bottom float64) [][2]float64 {
	if right <= left || bottom <= top {
		return nil
	}
	return [][2]float64{{left, top}, {right, top}, {right, bottom}, {left, bottom}}
}
