package mistral

type Response struct {
	Model string `json:"model"`
	Pages []Page `json:"pages"`
}

type Page struct {
	Index      int         `json:"index"`
	Dimensions *Dimensions `json:"dimensions"`

	Markdown string  `json:"markdown"`
	Blocks   []Block `json:"blocks"`
	Images   []Block `json:"images"`
}

type Block struct {
	Content string `json:"content"`

	TopLeftX     *float64 `json:"top_left_x"`
	TopLeftY     *float64 `json:"top_left_y"`
	BottomRightX *float64 `json:"bottom_right_x"`
	BottomRightY *float64 `json:"bottom_right_y"`

	ConfidenceScores struct {
		AverageContent float64 `json:"average_content_confidence_score"`
	} `json:"confidence_scores"`
}

type Dimensions struct {
	DPI int `json:"dpi"`

	Width  int `json:"width"`
	Height int `json:"height"`
}
