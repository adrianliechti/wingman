package docling

import (
	"maps"
	"net/http"
	"slices"
)

type Option func(*Client)

func WithClient(client *http.Client) Option {
	return func(c *Client) {
		c.client = client
	}
}

func WithToken(token string) Option {
	return func(c *Client) {
		c.token = token
	}
}

// Input formats for Docling Serve v1.42.0 (Docling v2.158.0):
// https://github.com/docling-project/docling/blob/v2.158.0/docling/datamodel/base_models.py
var SupportedExtensions = []string{
	".pdf", ".jpeg", ".jpg", ".png", ".bmp", ".tif", ".tiff", ".webp", ".gif",
	".docx", ".dotx", ".docm", ".dotm", ".doc", ".dot", ".rtf",
	".pptx", ".potx", ".ppsx", ".pptm", ".potm", ".ppsm", ".ppt", ".pot", ".pps",
	".xlsx", ".xlsm", ".xltx", ".xltm", ".xls", ".xlt",
	".odt", ".ott", ".ods", ".ots", ".odp", ".otp",
	".pages", ".key", ".numbers",
	".html", ".htm", ".xhtml", ".mhtml", ".mht",
	".md", ".markdown", ".txt", ".text", ".qmd", ".rmd",
	".adoc", ".asciidoc", ".asc", ".csv", ".vtt", ".tex", ".latex",
	".xml", ".nxml", ".xbrl", ".dclg", ".dclg.xml", ".dclx", ".json",
	".tar.gz", ".wiki", ".wikitext", ".xml.gz", ".wiki.gz", ".wikitext.gz",
	".eml", ".msg", ".epub", ".boxnote", ".ics", ".ical", ".icalendar", ".ifb",
	".ebc", ".ebcdic", ".afp",
	".wav", ".mp3", ".m4a", ".aac", ".ogg", ".flac",
	".mp4", ".avi", ".mov", ".mkv", ".webm",
}

// Docling uses the uploaded filename for format detection. Give MIME-only
// uploads a recognized extension even when the host's MIME database lacks it.
var extensionForMediaType = map[string]string{
	"application/pdf": ".pdf",
	"image/jpeg":      ".jpg",
	"image/png":       ".png",
	"image/bmp":       ".bmp",
	"image/tiff":      ".tiff",
	"image/webp":      ".webp",
	"image/gif":       ".gif",

	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template": ".dotx",
	"application/vnd.ms-word.document.macroenabled.12":                        ".docm",
	"application/vnd.ms-word.template.macroenabled.12":                        ".dotm",
	"application/msword":   ".doc",
	"application/x-msword": ".doc",
	"application/rtf":      ".rtf",
	"text/rtf":             ".rtf",
	"application/x-rtf":    ".rtf",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
	"application/vnd.openxmlformats-officedocument.presentationml.template":     ".potx",
	"application/vnd.openxmlformats-officedocument.presentationml.slideshow":    ".ppsx",
	"application/vnd.ms-powerpoint.presentation.macroenabled.12":                ".pptm",
	"application/vnd.ms-powerpoint.template.macroenabled.12":                    ".potm",
	"application/vnd.ms-powerpoint.slideshow.macroenabled.12":                   ".ppsm",
	"application/vnd.ms-powerpoint":                                             ".ppt",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.template":      ".xltx",
	"application/vnd.ms-excel.sheet.macroenabled.12":                            ".xlsm",
	"application/vnd.ms-excel.template.macroenabled.12":                         ".xltm",
	"application/vnd.ms-excel":                                                  ".xls",
	"application/x-msexcel":                                                     ".xls",
	"application/vnd.oasis.opendocument.text":                                   ".odt",
	"application/vnd.oasis.opendocument.text-template":                          ".ott",
	"application/vnd.oasis.opendocument.spreadsheet":                            ".ods",
	"application/vnd.oasis.opendocument.spreadsheet-template":                   ".ots",
	"application/vnd.oasis.opendocument.presentation":                           ".odp",
	"application/vnd.oasis.opendocument.presentation-template":                  ".otp",
	"application/vnd.apple.pages":                                               ".pages",
	"application/x-iwork-pages-sffpages":                                        ".pages",
	"application/vnd.apple.keynote":                                             ".key",
	"application/x-iwork-keynote-sffkey":                                        ".key",
	"application/vnd.apple.numbers":                                             ".numbers",
	"application/x-iwork-numbers-sffnumbers":                                    ".numbers",

	"text/html":                   ".html",
	"application/xhtml+xml":       ".xhtml",
	"application/x-mimearchive":   ".mhtml",
	"multipart/related":           ".mhtml",
	"text/markdown":               ".md",
	"text/x-markdown":             ".md",
	"text/plain":                  ".txt",
	"text/asciidoc":               ".adoc",
	"text/csv":                    ".csv",
	"text/vtt":                    ".vtt",
	"text/x-tex":                  ".tex",
	"application/x-tex":           ".tex",
	"text/x-latex":                ".tex",
	"application/x-latex":         ".latex",
	"application/xml":             ".xml",
	"text/xml":                    ".xml",
	"application/json":            ".json",
	"application/mets+xml":        ".tar.gz",
	"message/rfc822":              ".eml",
	"application/vnd.ms-outlook":  ".msg",
	"application/epub+zip":        ".epub",
	"application/vnd.box.boxnote": ".boxnote",
	"text/calendar":               ".ics",
	"application/x-ebcdic":        ".ebc",
	"application/vnd.ibm.modcap":  ".afp",
	"application/x-afp":           ".afp",

	"audio/x-wav":      ".wav",
	"audio/wav":        ".wav",
	"audio/mpeg":       ".mp3",
	"audio/mp3":        ".mp3",
	"audio/mp4":        ".m4a",
	"audio/m4a":        ".m4a",
	"audio/aac":        ".aac",
	"audio/ogg":        ".ogg",
	"audio/flac":       ".flac",
	"audio/x-flac":     ".flac",
	"video/mp4":        ".mp4",
	"video/avi":        ".avi",
	"video/x-msvideo":  ".avi",
	"video/quicktime":  ".mov",
	"video/x-matroska": ".mkv",
	"video/webm":       ".webm",
}

var SupportedMimeTypes = slices.Sorted(maps.Keys(extensionForMediaType))
