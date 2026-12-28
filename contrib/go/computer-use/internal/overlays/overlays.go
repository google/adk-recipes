// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package overlays implements ADK Computer Use's thread-safe overlay state store and
// strict XML-based SVG sanitizer.
//
// All overlay cards are strictly typed JSON models clamped to <=420x420 in
// normalized 0..1000 screen coordinates. DiagramSvgBlock payloads are
// sanitized via encoding/xml before entering the store.
package overlays

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

const (
	// SVGNamespace is the canonical XML namespace set on sanitized <svg> roots.
	SVGNamespace = "http://www.w3.org/2000/svg"
	// XLinkNamespace is the XML namespace accepted only for xlink:href canonicalization.
	XLinkNamespace = "http://www.w3.org/1999/xlink"
	// MaxSVGBytes caps raw SVG input size before XML decoding.
	MaxSVGBytes = 128 * 1024
	// MaxSVGUseElements caps <use> expansions to prevent billion-laughs style DoS.
	MaxSVGUseElements = 64
	// MaxSVGUseDepth caps nested <use> indirection depth.
	MaxSVGUseDepth = 4
	// MaxSVGExpandedNodes caps total transitive nodes expanded across all <use> references.
	MaxSVGExpandedNodes = 256
)

// ErrUnsafeSVG is returned when SVG input cannot be safely parsed or sanitized.
var ErrUnsafeSVG = errors.New("unsafe SVG")

// allowedSVGTags maps lowercase tag names to canonical SVG element casing.
var allowedSVGTags = map[string]string{
	"circle":         "circle",
	"clippath":       "clipPath",
	"defs":           "defs",
	"desc":           "desc",
	"ellipse":        "ellipse",
	"g":              "g",
	"image":          "image",
	"line":           "line",
	"lineargradient": "linearGradient",
	"marker":         "marker",
	"mask":           "mask",
	"path":           "path",
	"pattern":        "pattern",
	"polygon":        "polygon",
	"polyline":       "polyline",
	"radialgradient": "radialGradient",
	"rect":           "rect",
	"stop":           "stop",
	"svg":            "svg",
	"symbol":         "symbol",
	"text":           "text",
	"title":          "title",
	"tspan":          "tspan",
	"use":            "use",
}

// allowedSVGAttrs maps lowercase attribute names to canonical SVG casing.
// Inline "style" and all event handlers are intentionally excluded.
var allowedSVGAttrs = map[string]string{
	"id":                  "id",
	"class":               "class",
	"role":                "role",
	"lang":                "lang",
	"aria-label":          "aria-label",
	"aria-labelledby":     "aria-labelledby",
	"aria-hidden":         "aria-hidden",
	"viewbox":             "viewBox",
	"preserveaspectratio": "preserveAspectRatio",
	"x":                   "x",
	"y":                   "y",
	"x1":                  "x1",
	"y1":                  "y1",
	"x2":                  "x2",
	"y2":                  "y2",
	"cx":                  "cx",
	"cy":                  "cy",
	"r":                   "r",
	"rx":                  "rx",
	"ry":                  "ry",
	"fx":                  "fx",
	"fy":                  "fy",
	"fr":                  "fr",
	"width":               "width",
	"height":              "height",
	"dx":                  "dx",
	"dy":                  "dy",
	"d":                   "d",
	"points":              "points",
	"transform":           "transform",
	"rotate":              "rotate",
	"orient":              "orient",
	"offset":              "offset",
	"fill":                "fill",
	"fill-opacity":        "fill-opacity",
	"fill-rule":           "fill-rule",
	"stroke":              "stroke",
	"stroke-width":        "stroke-width",
	"stroke-opacity":      "stroke-opacity",
	"stroke-linecap":      "stroke-linecap",
	"stroke-linejoin":     "stroke-linejoin",
	"stroke-dasharray":    "stroke-dasharray",
	"stroke-dashoffset":   "stroke-dashoffset",
	"stroke-miterlimit":   "stroke-miterlimit",
	"opacity":             "opacity",
	"color":               "color",
	"stop-color":          "stop-color",
	"stop-opacity":        "stop-opacity",
	"clip-path":           "clip-path",
	"clip-rule":           "clip-rule",
	"mask":                "mask",
	"marker-start":        "marker-start",
	"marker-mid":          "marker-mid",
	"marker-end":          "marker-end",
	"markerwidth":         "markerWidth",
	"markerheight":        "markerHeight",
	"markerunits":         "markerUnits",
	"refx":                "refX",
	"refy":                "refY",
	"gradientunits":       "gradientUnits",
	"gradienttransform":   "gradientTransform",
	"spreadmethod":        "spreadMethod",
	"patternunits":        "patternUnits",
	"patterncontentunits": "patternContentUnits",
	"patterntransform":    "patternTransform",
	"clippathunits":       "clipPathUnits",
	"maskunits":           "maskUnits",
	"maskcontentunits":    "maskContentUnits",
	"visibility":          "visibility",
	"display":             "display",
	"overflow":            "overflow",
	"vector-effect":       "vector-effect",
	"shape-rendering":     "shape-rendering",
	"paint-order":         "paint-order",
	"font-family":         "font-family",
	"font-size":           "font-size",
	"font-weight":         "font-weight",
	"font-style":          "font-style",
	"font-variant":        "font-variant",
	"text-anchor":         "text-anchor",
	"dominant-baseline":   "dominant-baseline",
	"alignment-baseline":  "alignment-baseline",
	"letter-spacing":      "letter-spacing",
	"word-spacing":        "word-spacing",
	"text-decoration":     "text-decoration",
	"direction":           "direction",
	"writing-mode":        "writing-mode",
	"textlength":          "textLength",
	"lengthadjust":        "lengthAdjust",
	"startoffset":         "startOffset",
	"pathlength":          "pathLength",
}

var safeImageDataPrefixes = []string{
	"data:image/png;base64,",
	"data:image/jpeg;base64,",
	"data:image/webp;base64,",
	"data:image/gif;base64,",
}

var (
	forbiddenDeclRe   = regexp.MustCompile(`(?i)<!\s*(doctype|entity)\b`)
	urlFuncRe         = regexp.MustCompile(`(?i)url\(\s*['"]?([^)'"]*)['"]?\s*\)`)
	controlAndSpaceRe = regexp.MustCompile(`[\x00-\x20]+`)
)

func compactLower(s string) string {
	return strings.ToLower(controlAndSpaceRe.ReplaceAllString(s, ""))
}

func hasUnsafeScheme(val string) bool {
	c := compactLower(val)
	for _, bad := range []string{
		"javascript:",
		"vbscript:",
		"file:",
		"blob:",
		"data:text/html",
		"data:application/",
		"data:image/svg",
		"expression(",
		"@import",
	} {
		if strings.Contains(c, bad) {
			return true
		}
	}
	return false
}

func hasExternalURLRef(val string) bool {
	c := compactLower(val)
	if !strings.Contains(c, "url(") {
		return false
	}
	// Reject CSS backslash escapes inside url()-bearing values.
	if strings.Contains(val, `\`) {
		return true
	}
	matches := urlFuncRe.FindAllStringSubmatch(val, -1)
	if len(matches) == 0 || len(matches) != strings.Count(c, "url(") {
		return true
	}
	for _, m := range matches {
		if len(m) < 2 {
			return true
		}
		target := strings.TrimSpace(m[1])
		if !strings.HasPrefix(target, "#") || len(target) < 2 || strings.ContainsAny(target, ":/\\") {
			return true
		}
	}
	return false
}

func isSafeImageDataURI(val string) bool {
	c := compactLower(val)
	for _, prefix := range safeImageDataPrefixes {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

type svgNode struct {
	name     string
	attrs    []xml.Attr
	children []*svgNode
	text     string
	tail     string
}

func isAllowedSVGNamespace(space string) bool {
	return space == "" || space == SVGNamespace
}

func sanitizeStartElement(se xml.StartElement) (*svgNode, bool) {
	if !isAllowedSVGNamespace(se.Name.Space) {
		return nil, false
	}
	local := strings.ToLower(se.Name.Local)
	canonicalTag, ok := allowedSVGTags[local]
	if !ok {
		return nil, false
	}

	node := &svgNode{name: canonicalTag}
	hasHref := false
	seenAttr := make(map[string]struct{}, len(se.Attr))

	for _, attr := range se.Attr {
		keyLocal := strings.ToLower(attr.Name.Local)
		keySpace := strings.ToLower(attr.Name.Space)

		// Drop namespace declarations; root <svg> emits the single canonical SVG xmlns.
		if keyLocal == "xmlns" || keySpace == "xmlns" || keySpace == "http://www.w3.org/2000/xmlns/" {
			continue
		}
		// Strip all inline event handlers (onclick, onload, onmouseover, ...).
		if strings.HasPrefix(keyLocal, "on") {
			continue
		}
		if hasUnsafeScheme(attr.Value) || hasExternalURLRef(attr.Value) {
			continue
		}

		if keyLocal == "href" {
			if attr.Name.Space != "" && attr.Name.Space != SVGNamespace && attr.Name.Space != XLinkNamespace {
				continue
			}
			trimmed := strings.TrimSpace(attr.Value)
			switch local {
			case "image":
				if !isSafeImageDataURI(trimmed) {
					return nil, false
				}
			case "use":
				if !strings.HasPrefix(trimmed, "#") || len(trimmed) < 2 || strings.ContainsAny(trimmed, ":/\\") {
					return nil, false
				}
			default:
				if !strings.HasPrefix(trimmed, "#") || len(trimmed) < 2 || strings.ContainsAny(trimmed, ":/\\") {
					continue
				}
			}
			// Canonicalize xlink:href to SVG 2 href.
			if _, dup := seenAttr["href"]; !dup {
				seenAttr["href"] = struct{}{}
				node.attrs = append(node.attrs, xml.Attr{
					Name:  xml.Name{Local: "href"},
					Value: trimmed,
				})
			}
			hasHref = true
			continue
		}

		if attr.Name.Space != "" && attr.Name.Space != SVGNamespace {
			continue
		}
		canonicalAttr, allowed := allowedSVGAttrs[keyLocal]
		if !allowed {
			continue
		}
		if _, dup := seenAttr[canonicalAttr]; dup {
			continue
		}
		seenAttr[canonicalAttr] = struct{}{}
		node.attrs = append(node.attrs, xml.Attr{
			Name:  xml.Name{Local: canonicalAttr},
			Value: attr.Value,
		})
	}

	if (local == "image" || local == "use") && !hasHref {
		return nil, false
	}
	return node, true
}

func encodeSVGNode(enc *xml.Encoder, n *svgNode) error {
	start := xml.StartElement{
		Name: xml.Name{Local: n.name},
		Attr: n.attrs,
	}
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	if n.text != "" {
		if err := enc.EncodeToken(xml.CharData(n.text)); err != nil {
			return err
		}
	}
	for _, child := range n.children {
		if err := encodeSVGNode(enc, child); err != nil {
			return err
		}
		if child.tail != "" {
			if err := enc.EncodeToken(xml.CharData(child.tail)); err != nil {
				return err
			}
		}
	}
	return enc.EncodeToken(start.End())
}

func svgNodeAttr(n *svgNode, key string) string {
	for _, a := range n.attrs {
		if a.Name.Local == key {
			return a.Value
		}
	}
	return ""
}

// validateSVGUseGraph builds the id -> #ref graph across the sanitized SVG tree,
// rejecting reference cycles, nesting depth > MaxSVGUseDepth, and transitive
// <use> expansion > MaxSVGExpandedNodes.
func validateSVGUseGraph(root *svgNode) error {
	idToNode := make(map[string]*svgNode)
	var indexIDs func(n *svgNode)
	indexIDs = func(n *svgNode) {
		if id := strings.TrimSpace(svgNodeAttr(n, "id")); id != "" {
			if _, exists := idToNode[id]; !exists {
				idToNode[id] = n
			}
		}
		for _, ch := range n.children {
			indexIDs(ch)
		}
	}
	indexIDs(root)

	expanded := 0
	activeIDs := make(map[string]bool)
	var walk func(n *svgNode, useDepth int) error
	walk = func(n *svgNode, useDepth int) error {
		if useDepth > 0 {
			expanded++
			if expanded > MaxSVGExpandedNodes {
				return fmt.Errorf("%w: SVG <use> expansion exceeds %d nodes", ErrUnsafeSVG, MaxSVGExpandedNodes)
			}
		}
		id := strings.TrimSpace(svgNodeAttr(n, "id"))
		pushedID := false
		if id != "" && !activeIDs[id] {
			activeIDs[id] = true
			pushedID = true
		}
		defer func() {
			if pushedID {
				delete(activeIDs, id)
			}
		}()

		if n.name == "use" {
			nextDepth := useDepth + 1
			if nextDepth > MaxSVGUseDepth {
				return fmt.Errorf("%w: SVG <use> nesting depth exceeds %d", ErrUnsafeSVG, MaxSVGUseDepth)
			}
			href := strings.TrimSpace(svgNodeAttr(n, "href"))
			if strings.HasPrefix(href, "#") && len(href) > 1 {
				targetID := href[1:]
				if activeIDs[targetID] {
					return fmt.Errorf("%w: SVG <use> reference cycle on #%s", ErrUnsafeSVG, targetID)
				}
				if target := idToNode[targetID]; target != nil {
					activeIDs[targetID] = true
					err := walk(target, nextDepth)
					delete(activeIDs, targetID)
					if err != nil {
						return err
					}
				}
			}
		}
		for _, ch := range n.children {
			if err := walk(ch, useDepth); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, 0)
}

// SanitizeSVG parses raw SVG through encoding/xml and returns a standalone safe
// <svg> string.
//
// It rejects DTD/ENTITY declarations, non-SVG roots, malformed XML, and
// oversized payloads; it strips <script>, <foreignObject>, <iframe>, on* event
// attributes, javascript: URIs, and external <image>/<use> URLs.
func SanitizeSVG(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: SVG content must be non-empty", ErrUnsafeSVG)
	}
	if len(raw) > MaxSVGBytes {
		return "", fmt.Errorf("%w: SVG exceeds %d byte limit", ErrUnsafeSVG, MaxSVGBytes)
	}
	if forbiddenDeclRe.MatchString(raw) {
		return "", fmt.Errorf("%w: DTD and ENTITY declarations are forbidden", ErrUnsafeSVG)
	}

	dec := xml.NewDecoder(strings.NewReader(raw))
	dec.Strict = true

	var root *svgNode
	var stack []*svgNode
	skipDepth := 0
	useCount := 0

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("%w: invalid XML: %v", ErrUnsafeSVG, err)
		}

		switch t := tok.(type) {
		case xml.Directive:
			return "", fmt.Errorf("%w: XML directives (DTD/ENTITY) are forbidden", ErrUnsafeSVG)

		case xml.StartElement:
			if !isAllowedSVGNamespace(t.Name.Space) {
				return "", fmt.Errorf("%w: non-SVG XML namespace %q is forbidden", ErrUnsafeSVG, t.Name.Space)
			}
			if skipDepth > 0 {
				skipDepth++
				continue
			}
			if root == nil {
				if strings.ToLower(t.Name.Local) != "svg" {
					return "", fmt.Errorf("%w: root element must be <svg>, got <%s>", ErrUnsafeSVG, t.Name.Local)
				}
				node, ok := sanitizeStartElement(t)
				if !ok {
					return "", fmt.Errorf("%w: invalid root <svg>", ErrUnsafeSVG)
				}
				root = node
				stack = append(stack, node)
				continue
			}
			if len(stack) == 0 {
				return "", fmt.Errorf("%w: unexpected trailing element <%s>", ErrUnsafeSVG, t.Name.Local)
			}
			node, ok := sanitizeStartElement(t)
			if !ok {
				skipDepth = 1
				continue
			}
			if node.name == "use" {
				useCount++
				if useCount > MaxSVGUseElements {
					return "", fmt.Errorf(
						"%w: SVG exceeds maximum of %d <use> elements",
						ErrUnsafeSVG,
						MaxSVGUseElements,
					)
				}
			}
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, node)
			stack = append(stack, node)

		case xml.EndElement:
			if skipDepth > 0 {
				skipDepth--
				continue
			}
			if len(stack) == 0 {
				return "", fmt.Errorf("%w: unexpected closing tag </%s>", ErrUnsafeSVG, t.Name.Local)
			}
			stack = stack[:len(stack)-1]

		case xml.CharData:
			if skipDepth > 0 || len(stack) == 0 {
				continue
			}
			parent := stack[len(stack)-1]
			text := string(t)
			if len(parent.children) == 0 {
				parent.text += text
			} else {
				parent.children[len(parent.children)-1].tail += text
			}

		case xml.Comment, xml.ProcInst:
			// Ignore comments and XML processing instructions.
		}
	}

	if root == nil {
		return "", fmt.Errorf("%w: missing <svg> root element", ErrUnsafeSVG)
	}
	if len(stack) != 0 || skipDepth != 0 {
		return "", fmt.Errorf("%w: unclosed XML elements", ErrUnsafeSVG)
	}

	if err := validateSVGUseGraph(root); err != nil {
		return "", err
	}

	root.attrs = append([]xml.Attr{{Name: xml.Name{Local: "xmlns"}, Value: SVGNamespace}}, root.attrs...)

	var buf bytes.Buffer
	enc := xml.NewEncoder(&buf)
	if err := encodeSVGNode(enc, root); err != nil {
		return "", fmt.Errorf("%w: encode sanitized SVG: %v", ErrUnsafeSVG, err)
	}
	if err := enc.Flush(); err != nil {
		return "", fmt.Errorf("%w: flush sanitized SVG: %v", ErrUnsafeSVG, err)
	}
	return buf.String(), nil
}

// SVGToDataURI sanitizes raw SVG and returns a safe data:image/svg+xml;base64 URI.
func SVGToDataURI(raw string) (string, error) {
	clean, err := SanitizeSVG(raw)
	if err != nil {
		return "", err
	}
	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(clean)), nil
}

func sanitizeBlocks(blocks []protocol.CardBlock) ([]protocol.CardBlock, error) {
	if len(blocks) == 0 {
		return []protocol.CardBlock{}, nil
	}
	out := make([]protocol.CardBlock, len(blocks))
	for i, b := range blocks {
		if b.Kind == protocol.BlockKindDiagramSVG {
			if b.DiagramSVG == nil {
				return nil, fmt.Errorf("%w: nil diagram_svg block", ErrUnsafeSVG)
			}
			clean, err := SanitizeSVG(b.DiagramSVG.SVG)
			if err != nil {
				return nil, err
			}
			copied := *b.DiagramSVG
			copied.Kind = protocol.BlockKindDiagramSVG
			copied.SVG = clean
			out[i] = protocol.CardBlock{
				Kind:       protocol.BlockKindDiagramSVG,
				DiagramSVG: &copied,
			}
		} else {
			out[i] = b
		}
	}
	return out, nil
}

// Option configures a Store.
type Option func(*Store)

// WithClock overrides the clock used for TTL and UpdatedAt timestamps.
func WithClock(fn func() float64) Option {
	return func(s *Store) {
		if fn != nil {
			s.clock = fn
		}
	}
}

// WithTextStyle sets the default foreground and background colors for banners.
func WithTextStyle(fg, bg string) Option {
	return func(s *Store) {
		if clean := protocol.SanitizeCSSColor(fg, false); clean != "" {
			s.textFg = clean
		}
		if clean := protocol.SanitizeCSSColor(bg, true); clean != "" {
			s.textBg = clean
		}
	}
}

// Store maintains live overlay annotations, typed cards, caption banners, and
// ghost cursor state with concurrent RWMutex safety and TTL expiry.
type Store struct {
	mu          sync.RWMutex
	clock       func() float64
	textFg      string
	textBg      string
	annotations map[string]protocol.Annotation
	cards       map[string]protocol.OverlayCard
	banner      *protocol.OverlayTextBanner
	cursor      *protocol.GhostCursor
	version     int64
}

// NewStore creates a new empty thread-safe overlay Store.
func NewStore(opts ...Option) *Store {
	s := &Store{
		clock:       func() float64 { return float64(time.Now().UnixNano()) / 1e9 },
		textFg:      "#ffffff",
		textBg:      "rgba(15, 23, 42, 0.88)",
		annotations: make(map[string]protocol.Annotation),
		cards:       make(map[string]protocol.OverlayCard),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Version returns the monotonically increasing overlay state version.
func (s *Store) Version() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.version
}

// AddAnnotation inserts or replaces a screen annotation.
func (s *Store) AddAnnotation(ann protocol.Annotation) (protocol.Annotation, error) {
	if ann.ID == "" {
		return protocol.Annotation{}, errors.New("annotation id must not be empty")
	}
	if !ann.Kind.Valid() {
		return protocol.Annotation{}, fmt.Errorf("invalid annotation kind %q", ann.Kind)
	}
	switch ann.Kind {
	case protocol.AnnotationSVG:
		cleanSVG, err := SanitizeSVG(ann.SVG)
		if err != nil {
			return protocol.Annotation{}, fmt.Errorf("sanitize annotation svg: %w", err)
		}
		ann.SVG = cleanSVG
		if ann.W <= 0 {
			ann.W = 180
		}
		if ann.H <= 0 {
			ann.H = ann.W
		}
	case protocol.AnnotationSpotlight:
		if ann.W <= 0 {
			ann.W = 180
		}
		if ann.H <= 0 {
			ann.H = 90
		}
	case protocol.AnnotationDragPath:
		if ann.X2 == nil || ann.Y2 == nil {
			if len(ann.Points) >= 2 {
				last := ann.Points[len(ann.Points)-1]
				lx, ly := last[0], last[1]
				ann.X2, ann.Y2 = &lx, &ly
			} else {
				tx := ann.X + 140
				if tx > protocol.CoordMax {
					tx = ann.X - 140
				}
				ty := ann.Y
				ann.X2, ann.Y2 = &tx, &ty
			}
		}
	case protocol.AnnotationStep:
		if ann.StepNumber < 0 {
			ann.StepNumber = 0
		}
		if ann.Checked && ann.Color == "" {
			ann.Color = "#10b981"
		}
	case protocol.AnnotationSticker, protocol.AnnotationShape, protocol.AnnotationTextField:
		ann = applyPrimitiveDefaults(ann)
	}
	// Never retain unsanitized raw SVG on non-SVG annotation kinds.
	if ann.Kind != protocol.AnnotationSVG {
		ann.SVG = ""
	}
	ann.Clamp()

	s.mu.Lock()
	defer s.mu.Unlock()
	if ann.CreatedAt <= 0 {
		ann.CreatedAt = s.clock()
	}
	s.annotations[ann.ID] = ann
	s.version++
	return ann, nil
}

// RemoveAnnotation deletes an annotation by id.
func (s *Store) RemoveAnnotation(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.annotations[id]; !ok {
		return false
	}
	delete(s.annotations, id)
	s.version++
	return true
}

// NumberBadge describes one numbered control coordinate for "show numbers" SoM badges.
type NumberBadge struct {
	Ref   int    `json:"ref"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	W     int    `json:"w,omitempty"`
	H     int    `json:"h,omitempty"`
	Label string `json:"label,omitempty"`
}

const (
	maxNumberBadges   = 32
	numberBadgeIDPref = "som-badge-"
	numberBadgeMinDX  = 24
	numberBadgeMinDY  = 22
	defaultBadgeTTLS  = 20.0
)

// ShowNumberedBadges replaces any existing Set-of-Mark numbered badges with up
// to 32 collision-filtered #1..#32 badge annotations (20s default TTL).
func (s *Store) ShowNumberedBadges(items []NumberBadge, ttlS float64) []protocol.Annotation {
	if math.IsNaN(ttlS) || math.IsInf(ttlS, 0) || ttlS <= 0 {
		ttlS = defaultBadgeTTLS
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.clock()
	for id := range s.annotations {
		if strings.HasPrefix(id, numberBadgeIDPref) {
			delete(s.annotations, id)
		}
	}

	type placed struct{ x, y int }
	var kept []placed
	out := make([]protocol.Annotation, 0, min(len(items), maxNumberBadges))
	for _, it := range items {
		if len(out) >= maxNumberBadges {
			break
		}
		if it.Ref <= 0 {
			continue
		}
		// Anchor near top-left of the control when bounding box is available.
		bx, by := it.X, it.Y
		if it.W > 0 {
			bx = it.X - it.W/2
		}
		if it.H > 0 {
			by = it.Y - it.H/2
		}
		if bx < 4 {
			bx = 4
		} else if bx > 980 {
			bx = 980
		}
		if by < 4 {
			by = 4
		} else if by > 980 {
			by = 980
		}
		collides := false
		for _, p := range kept {
			dx := bx - p.x
			if dx < 0 {
				dx = -dx
			}
			dy := by - p.y
			if dy < 0 {
				dy = -dy
			}
			if dx < numberBadgeMinDX && dy < numberBadgeMinDY {
				collides = true
				break
			}
		}
		if collides {
			continue
		}
		ann := protocol.Annotation{
			ID:        fmt.Sprintf("%s%d", numberBadgeIDPref, it.Ref),
			Kind:      protocol.AnnotationNote,
			X:         bx,
			Y:         by,
			Label:     fmt.Sprintf("#%d", it.Ref),
			Color:     "#ffffff",
			BgColor:   "#1d4ed8",
			TTLS:      ttlS,
			CreatedAt: now,
		}
		ann.Clamp()
		s.annotations[ann.ID] = ann
		kept = append(kept, placed{x: ann.X, y: ann.Y})
		out = append(out, ann)
	}
	s.version++
	return out
}

// ShowCard sanitizes SVG blocks, clamps dimensions to <=420x420, and stores card.
func (s *Store) ShowCard(card protocol.OverlayCard) (protocol.OverlayCard, error) {
	if card.ID == "" {
		return protocol.OverlayCard{}, errors.New("card id must not be empty")
	}
	cleanBlocks, err := sanitizeBlocks(card.Blocks)
	if err != nil {
		return protocol.OverlayCard{}, err
	}
	card.Blocks = cleanBlocks
	card.Clamp()

	s.mu.Lock()
	defer s.mu.Unlock()
	card.UpdatedAt = s.clock()
	s.cards[card.ID] = card
	s.version++
	return card, nil
}

// UpdateCard applies a partial CardPatch to an existing card. Returns nil, nil if not found.
func (s *Store) UpdateCard(id string, patch protocol.CardPatch) (*protocol.OverlayCard, error) {
	var cleanBlocks []protocol.CardBlock
	if patch.Blocks != nil {
		var err error
		cleanBlocks, err = sanitizeBlocks(*patch.Blocks)
		if err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.cards[id]
	if !ok {
		return nil, nil
	}
	if patch.Title != nil {
		existing.Title = *patch.Title
	}
	if patch.Subtitle != nil {
		existing.Subtitle = *patch.Subtitle
	}
	if patch.X != nil {
		existing.X = *patch.X
	}
	if patch.Y != nil {
		existing.Y = *patch.Y
	}
	if patch.W != nil {
		existing.W = *patch.W
	}
	if patch.H != nil {
		existing.H = *patch.H
	}
	if patch.Blocks != nil {
		existing.Blocks = cleanBlocks
	}
	if patch.BgColor != nil {
		existing.BgColor = *patch.BgColor
	}
	if patch.FgColor != nil {
		existing.FgColor = *patch.FgColor
	}
	if patch.AccentColor != nil {
		existing.AccentColor = *patch.AccentColor
	}
	if patch.Pinned != nil {
		existing.Pinned = *patch.Pinned
	}
	if patch.TTLS != nil {
		existing.TTLS = *patch.TTLS
	}
	existing.Clamp()
	existing.UpdatedAt = s.clock()
	s.cards[id] = existing
	s.version++
	copyCard := existing
	return &copyCard, nil
}

// RemoveCard deletes a card by id.
func (s *Store) RemoveCard(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.cards[id]; !ok {
		return false
	}
	delete(s.cards, id)
	s.version++
	return true
}

// ShowText displays or updates the floating caption banner.
func (s *Store) ShowText(text, fgColor, bgColor string, ttlS float64) protocol.OverlayTextBanner {
	if math.IsNaN(ttlS) || math.IsInf(ttlS, 0) || ttlS < 0 {
		ttlS = 0
	}
	fgColor = protocol.SanitizeCSSColor(fgColor, false)
	bgColor = protocol.SanitizeCSSColor(bgColor, true)
	s.mu.Lock()
	defer s.mu.Unlock()
	if fgColor == "" {
		fgColor = s.textFg
	}
	if bgColor == "" {
		bgColor = s.textBg
	}
	banner := protocol.OverlayTextBanner{
		Text:      text,
		FgColor:   fgColor,
		BgColor:   bgColor,
		UpdatedAt: s.clock(),
		TTLS:      ttlS,
	}
	s.banner = &banner
	s.version++
	return banner
}

// SetTextStyle updates default banner colors and re-styles any active banner.
func (s *Store) SetTextStyle(fgColor, bgColor *string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	fgUpdated := false
	bgUpdated := false
	if fgColor != nil {
		if clean := protocol.SanitizeCSSColor(*fgColor, false); clean != "" {
			fgUpdated = true
			if clean != s.textFg {
				s.textFg = clean
				changed = true
			}
		}
	}
	if bgColor != nil {
		if clean := protocol.SanitizeCSSColor(*bgColor, true); clean != "" {
			bgUpdated = true
			if clean != s.textBg {
				s.textBg = clean
				changed = true
			}
		}
	}
	if s.banner != nil && (fgUpdated || bgUpdated) {
		b := *s.banner
		b.FgColor = s.textFg
		b.BgColor = s.textBg
		s.banner = &b
		changed = true
	}
	if changed {
		s.version++
	}
}

// ClearText clears the active caption banner.
func (s *Store) ClearText() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.banner == nil {
		return false
	}
	s.banner = nil
	s.version++
	return true
}

// SetCursor positions and optionally displays the ghost cursor in 0..1000 coords.
func (s *Store) SetCursor(x, y int, visible bool, label string) protocol.GhostCursor {
	return s.SetCursorWithAction(x, y, visible, label, "")
}

// SetCursorWithAction positions the ghost cursor and tags it with a semantic
// action_kind (click, double_click, right_click, drag, safety_blocked) so the
// overlay can render action-coded ripples.
func (s *Store) SetCursorWithAction(x, y int, visible bool, label, actionKind string) protocol.GhostCursor {
	if x < 0 {
		x = 0
	} else if x > protocol.CoordMax {
		x = protocol.CoordMax
	}
	if y < 0 {
		y = 0
	} else if y > protocol.CoordMax {
		y = protocol.CoordMax
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := protocol.GhostCursor{
		X:          x,
		Y:          y,
		Visible:    visible,
		Label:      label,
		ActionKind: strings.TrimSpace(actionKind),
		UpdatedAt:  s.clock(),
	}
	s.cursor = &cur
	s.version++
	return cur
}

// HideCursor marks the ghost cursor hidden.
func (s *Store) HideCursor() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cursor == nil || !s.cursor.Visible {
		return false
	}
	cur := *s.cursor
	cur.Visible = false
	cur.UpdatedAt = s.clock()
	s.cursor = &cur
	s.version++
	return true
}

// Dismiss removes a single overlay element by card id, annotation id, "banner", or "cursor".
func (s *Store) Dismiss(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dismissLocked(id) {
		s.version++
		return true
	}
	return false
}

func (s *Store) dismissLocked(id string) bool {
	if _, ok := s.cards[id]; ok {
		delete(s.cards, id)
		return true
	}
	if _, ok := s.annotations[id]; ok {
		delete(s.annotations, id)
		return true
	}
	if id == "banner" && s.banner != nil {
		s.banner = nil
		return true
	}
	if id == "cursor" && s.cursor != nil && s.cursor.Visible {
		cur := *s.cursor
		cur.Visible = false
		cur.UpdatedAt = s.clock()
		s.cursor = &cur
		return true
	}
	return false
}

// Clear removes either the named ids or all transient overlays (plus pinned cards when includePinned is true).
func (s *Store) Clear(ids []string, includePinned bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	if ids != nil {
		removed := 0
		for _, id := range ids {
			if s.dismissLocked(id) {
				removed++
			}
		}
		if removed > 0 {
			s.version++
		}
		return removed
	}

	removed := len(s.annotations)
	clear(s.annotations)

	for cid, card := range s.cards {
		if includePinned || !card.Pinned {
			delete(s.cards, cid)
			removed++
		}
	}
	if s.banner != nil {
		s.banner = nil
		removed++
	}
	if s.cursor != nil && s.cursor.Visible {
		s.cursor = nil
		removed++
	}
	if removed > 0 {
		s.version++
	}
	return removed
}

func (s *Store) pruneExpiredLocked(now float64) int {
	removed := 0
	for aid, ann := range s.annotations {
		if ann.TTLS > 0 && (now-ann.CreatedAt) >= ann.TTLS {
			delete(s.annotations, aid)
			removed++
		}
	}
	for cid, card := range s.cards {
		if !card.Pinned && card.TTLS > 0 && (now-card.UpdatedAt) >= card.TTLS {
			delete(s.cards, cid)
			removed++
		}
	}
	if s.banner != nil && s.banner.TTLS > 0 && (now-s.banner.UpdatedAt) >= s.banner.TTLS {
		s.banner = nil
		removed++
	}
	if removed > 0 {
		s.version++
	}
	return removed
}

// PruneExpired removes annotations, unpinned cards, and banners whose TTL has elapsed.
func (s *Store) PruneExpired() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneExpiredLocked(s.clock())
}

// Snapshot prunes expired overlays and returns a deterministic point-in-time copy.
func (s *Store) Snapshot() protocol.OverlaySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(s.clock())

	anns := make([]protocol.Annotation, 0, len(s.annotations))
	for _, a := range s.annotations {
		anns = append(anns, a)
	}
	sort.Slice(anns, func(i, j int) bool { return anns[i].ID < anns[j].ID })

	cards := make([]protocol.OverlayCard, 0, len(s.cards))
	for _, c := range s.cards {
		cards = append(cards, c)
	}
	sort.Slice(cards, func(i, j int) bool { return cards[i].ID < cards[j].ID })

	var banner *protocol.OverlayTextBanner
	if s.banner != nil {
		b := *s.banner
		banner = &b
	}
	var cursor *protocol.GhostCursor
	if s.cursor != nil {
		c := *s.cursor
		cursor = &c
	}
	return protocol.OverlaySnapshot{
		Annotations: anns,
		Cards:       cards,
		Banner:      banner,
		Cursor:      cursor,
		Version:     s.version,
	}
}
