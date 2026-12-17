package hardtest

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"slices"
	"strings"
)

// Screen simulates a desktop with a red, a green and a blue square. A left
// click inside the green square turns it purple, so a model can only report
// the new color after its click landed and a later screenshot reached it.
type Screen struct {
	Width, Height int

	Clicks  [][2]int
	Typed   string
	Keys    []string
	Actions []string

	cursor  [2]int
	clicked bool
}

var (
	squareRed   = image.Rect(100, 260, 300, 460)
	squareGreen = image.Rect(412, 260, 612, 460)
	squareBlue  = image.Rect(724, 260, 924, 460)
)

func NewScreen() *Screen {
	return &Screen{Width: 1024, Height: 768}
}

const ComputerPrompt = "Use the computer tool. The screen shows a red, a green and a blue square. " +
	"Take a screenshot, click the center of the green square with the left mouse button, type ORCHID and press Enter. " +
	"Then take another screenshot: the square you clicked has changed color. " +
	"Reply with only that new color as one lowercase English word. This is a synthetic test screen, not a real desktop."

func (s *Screen) PNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, s.Width, s.Height))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{245, 245, 245, 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(0, 0, s.Width, 40), image.NewUniform(color.RGBA{60, 60, 70, 255}), image.Point{}, draw.Src)
	green := color.RGBA{0, 170, 60, 255}
	if s.clicked {
		green = color.RGBA{130, 0, 170, 255}
	}
	for _, square := range []struct {
		rect image.Rectangle
		fill color.RGBA
	}{
		{squareRed, color.RGBA{220, 30, 30, 255}},
		{squareGreen, green},
		{squareBlue, color.RGBA{30, 70, 220, 255}},
	} {
		draw.Draw(img, square.rect, image.NewUniform(square.fill), image.Point{}, draw.Src)
	}
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

func (s *Screen) DataURL() string {
	return "data:image/png;base64," + s.Base64()
}

func (s *Screen) Base64() string {
	return base64.StdEncoding.EncodeToString(s.PNG())
}

func (s *Screen) click(x, y int) {
	s.Clicks = append(s.Clicks, [2]int{x, y})
	if image.Pt(x, y).In(squareGreen) {
		s.clicked = true
	}
}

// Act applies one action in either the Responses batch format ({"type":
// "click", "x": .., "y": ..}) or the Messages format ({"action":
// "left_click", "coordinate": [x, y]}). A Messages click or scroll without
// a coordinate acts at the cursor. Unsupported actions are errors.
func (s *Screen) Act(action map[string]any) error {
	kind, _ := action["type"].(string)
	name, messages := action["action"].(string)
	if messages {
		kind = name
	}
	s.Actions = append(s.Actions, kind)
	point := func() (int, int, error) {
		x, okX := asInt(action["x"])
		y, okY := asInt(action["y"])
		if coordinate, ok := action["coordinate"].([]any); ok && len(coordinate) == 2 {
			x, okX = asInt(coordinate[0])
			y, okY = asInt(coordinate[1])
		} else if messages && kind != "mouse_move" {
			x, y, okX, okY = s.cursor[0], s.cursor[1], true, true
		}
		if !okX || !okY {
			return 0, 0, fmt.Errorf("%s requires integer coordinates", kind)
		}
		s.cursor = [2]int{x, y}
		return x, y, nil
	}

	switch kind {
	case "screenshot", "wait", "cursor_position", "zoom":
		return nil
	case "click", "left_click", "double_click", "triple_click":
		x, y, err := point()
		if err != nil {
			return err
		}
		if button, _ := action["button"].(string); button != "" && button != "left" {
			s.Clicks = append(s.Clicks, [2]int{x, y})
			return nil
		}
		s.click(x, y)
	case "move", "mouse_move", "right_click", "middle_click", "scroll":
		_, _, err := point()
		return err
	case "type":
		text, _ := action["text"].(string)
		s.Typed += text
	case "keypress":
		keys, _ := action["keys"].([]any)
		var names []string
		for _, key := range keys {
			name, _ := key.(string)
			names = append(names, name)
		}
		s.Keys = append(s.Keys, strings.Join(names, "+"))
	case "key":
		text, _ := action["text"].(string)
		s.Keys = append(s.Keys, text)
	default:
		return fmt.Errorf("unsupported action %q", kind)
	}
	return nil
}

// RequireComputerOutcome checks the click, the typed text, Enter and the
// reported color.
func RequireComputerOutcome(t interface {
	Helper()
	Errorf(string, ...any)
}, label string, s *Screen, answer string) {
	t.Helper()

	if !s.clicked {
		t.Errorf("[%s] no left click inside the green square %v: clicks %v", label, squareGreen, s.Clicks)
	}
	if !strings.Contains(s.Typed, "ORCHID") {
		t.Errorf("[%s] typed %q, want ORCHID", label, s.Typed)
	}
	if !slices.ContainsFunc(s.Keys, func(key string) bool {
		key = strings.ToLower(key)
		return key == "enter" || key == "return" || key == "kp_enter"
	}) {
		t.Errorf("[%s] Enter was not pressed: keys %v", label, s.Keys)
	}
	if answer := strings.ToLower(answer); !strings.Contains(answer, "purple") && !strings.Contains(answer, "violet") {
		t.Errorf("[%s] answer %q does not report the purple square", label, answer)
	}
}
