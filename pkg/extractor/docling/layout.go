package docling

import (
	"cmp"
	"slices"

	"github.com/adrianliechti/wingman/pkg/extractor"
)

// Only the fields of DoclingDocument needed to locate content on the page.
type documentLayout struct {
	Pages map[int]struct {
		PageNo int `json:"page_no"`
		Size   struct {
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
		} `json:"size"`
	} `json:"pages"`
	Texts    []item `json:"texts"`
	Pictures []item `json:"pictures"`
	Tables   []struct {
		Prov []provenance `json:"prov"`
		Data struct {
			Cells []struct {
				Text string      `json:"text"`
				Box  boundingBox `json:"bbox"`
			} `json:"table_cells"`
		} `json:"data"`
	} `json:"tables"`
}

type item struct {
	Label string       `json:"label"`
	Text  string       `json:"text"`
	Orig  string       `json:"orig"`
	Prov  []provenance `json:"prov"`
}

type provenance struct {
	PageNo   int         `json:"page_no"`
	Box      boundingBox `json:"bbox"`
	CharSpan []int       `json:"charspan"`
}

type boundingBox struct {
	Left   *float64 `json:"l"`
	Top    *float64 `json:"t"`
	Right  *float64 `json:"r"`
	Bottom *float64 `json:"b"`
	Origin string   `json:"coord_origin"`
}

func (b boundingBox) polygon(height float64) [][2]float64 {
	if b.Left == nil || b.Top == nil || b.Right == nil || b.Bottom == nil {
		return nil
	}
	top, bottom := *b.Top, *b.Bottom
	switch b.Origin {
	case "BOTTOMLEFT":
		top, bottom = height-top, height-bottom
	case "", "TOPLEFT":
	default:
		return nil
	}
	return extractor.RectanglePolygon(*b.Left, top, *b.Right, bottom)
}

func (layout documentLayout) addTo(result *extractor.Document) {
	heights := make(map[int]float64, len(layout.Pages))
	for key, p := range layout.Pages {
		page := cmp.Or(p.PageNo, key)
		if page <= 0 || p.Size.Width <= 0 || p.Size.Height <= 0 {
			continue
		}
		heights[page] = p.Size.Height
		result.Pages = append(result.Pages, extractor.Page{
			Page: page, Unit: "point", Width: p.Size.Width, Height: p.Size.Height,
		})
	}
	if len(heights) == 0 {
		return
	}
	slices.SortFunc(result.Pages, func(a, b extractor.Page) int { return cmp.Compare(a.Page, b.Page) })

	add := func(page int, box boundingBox, text string, state extractor.BlockState) {
		height, ok := heights[page]
		if !ok {
			return
		}
		if polygon := box.polygon(height); polygon != nil {
			result.Blocks = append(result.Blocks, extractor.Block{
				Page: page, Text: text, State: state, Polygon: polygon,
			})
		}
	}

	for _, t := range layout.Texts {
		if len(t.Prov) == 0 {
			continue
		}
		var state extractor.BlockState
		switch t.Label {
		case "checkbox_selected":
			state = extractor.BlockStateChecked
		case "checkbox_unselected":
			state = extractor.BlockStateUnchecked
		}
		// A merged paragraph can span multiple pages. Docling indexes Unicode
		// characters in the item's text, independently of the exported Markdown.
		text := cmp.Or(t.Text, t.Orig)
		chars := []rune(text)
		for _, p := range t.Prov {
			part := text
			if s := p.CharSpan; len(s) == 2 && 0 <= s[0] && s[0] < s[1] && s[1] <= len(chars) {
				part = string(chars[s[0]:s[1]])
			}
			add(p.PageNo, p.Box, part, state)
		}
	}
	for _, table := range layout.Tables {
		// Cell boxes have no page number. Only use them for single-page tables.
		start := len(result.Blocks)
		if len(table.Prov) == 1 {
			for _, cell := range table.Data.Cells {
				add(table.Prov[0].PageNo, cell.Box, cell.Text, extractor.BlockStateNone)
			}
		}
		if len(result.Blocks) == start {
			for _, p := range table.Prov {
				add(p.PageNo, p.Box, "", extractor.BlockStateNone)
			}
		}
	}
	for _, picture := range layout.Pictures {
		for _, p := range picture.Prov {
			add(p.PageNo, p.Box, "", extractor.BlockStateNone)
		}
	}
	slices.SortStableFunc(result.Blocks, func(a, b extractor.Block) int { return cmp.Compare(a.Page, b.Page) })
}
