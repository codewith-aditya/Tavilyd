package extract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/astralabs/tavilyd/internal/llm"
)

const (
	// MaxSchemaProperties caps the properties a caller schema may declare.
	MaxSchemaProperties = 32
	// MaxSchemaBytes caps the serialized size of a caller schema.
	MaxSchemaBytes = 8 << 10
	// MaxStructuredChars caps the page Markdown handed to the model. The tail of
	// a long page is dropped: a prompt that does not fit the context window is a
	// failed request, while a truncated page still yields the fields near the top.
	MaxStructuredChars = 12000
	// MaxExtractPromptRunes caps extract_prompt; longer prompts are truncated.
	MaxExtractPromptRunes = 2000
	// ModeLLM and ModeDeterministic are the X-Extract-Mode values: they tell a
	// caller whether the object came from the model or from the local field table.
	ModeLLM           = "llm"
	ModeDeterministic = "deterministic"
)

const (
	// summaryChars is how much of the readable text the deterministic summary keeps.
	summaryChars = 240
	// maxLinks caps the links array: a page with hundreds of links would push the
	// object past what an agent wants to read.
	maxLinks = 20
	// structuredMaxTokens bounds one JSON answer; a 32-property object fits easily.
	structuredMaxTokens = 1024
	// defaultStructuredTimeout bounds one model call when config sets none.
	defaultStructuredTimeout = 20 * time.Second
)

// structuredSystemPrompt is the first message of every JSON extraction call.
const structuredSystemPrompt = "You extract structured data from one web page. " +
	"Reply with JSON only: a single object with exactly the requested properties, no prose and no markdown fences. " +
	"Use null when the page does not state a value."

// unsupportedKeywords are rejected instead of ignored. Ignoring them would
// silently change the shape of the response, which is exactly what a caller
// using oneOf or $ref is trying to pin down.
var unsupportedKeywords = []string{
	"oneOf", "anyOf", "allOf", "not", "if", "then", "else", "$ref", "$defs",
	"definitions", "patternProperties", "dependentSchemas", "dependentRequired",
	"contains", "additionalItems", "propertyNames",
}

// supportedTypes are the value types a caller schema may use. Nesting stops at
// one level (object members and array items, no deeper): a deeper schema is a
// contract this server cannot honour reliably with either path.
var supportedTypes = map[string]bool{
	"string": true, "number": true, "integer": true, "boolean": true,
	"object": true, "array": true,
}

// reMarkdownLink matches inline Markdown links, capturing the leading "!" so
// images can be skipped: an image src is not a link a caller asked for.
var reMarkdownLink = regexp.MustCompile(`(!?)\[[^\]\n]*\]\(\s*([^)\s]+)`)

// schemaField is one compiled property, array item or object member.
type schemaField struct {
	Name     string
	Type     string
	Enum     []any
	Items    *schemaField  // array items
	Props    []schemaField // object members
	Required []string      // object-level required names
}

// StructuredSchema is a caller-supplied JSON Schema compiled for /extract. It is
// a deliberately small, predictable subset (type, properties, required, items,
// enum), not a JSON Schema implementation.
type StructuredSchema struct {
	fields   []schemaField
	required []string
	raw      map[string]any
}

// ParseSchema compiles a caller schema. Messages are caller-facing: the handler
// returns them verbatim as a 400.
func ParseSchema(raw map[string]any) (*StructuredSchema, error) {
	if len(raw) == 0 {
		return nil, errors.New(`json_schema is required when format=json, e.g. {"type":"object","properties":{"title":{"type":"string"}}}`)
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("json_schema is not a valid JSON object: %w", err)
	}
	if len(encoded) > MaxSchemaBytes {
		return nil, fmt.Errorf("json_schema is %d bytes, the limit is %d", len(encoded), MaxSchemaBytes)
	}
	if err := rejectKeywords(raw, "json_schema"); err != nil {
		return nil, err
	}
	if typ, ok := raw["type"].(string); !ok || !strings.EqualFold(strings.TrimSpace(typ), "object") {
		return nil, errors.New(`json_schema.type must be "object"`)
	}
	props, err := propertiesOf(raw, "json_schema")
	if err != nil {
		return nil, err
	}
	if len(props) == 0 {
		return nil, errors.New("json_schema.properties must declare at least one property")
	}
	names := sortedKeys(props)
	if len(names) > MaxSchemaProperties {
		return nil, fmt.Errorf("json_schema declares %d properties, the limit is %d", len(names), MaxSchemaProperties)
	}
	s := &StructuredSchema{raw: raw}
	for _, name := range names {
		spec, ok := props[name].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("json_schema.properties.%s must be an object", name)
		}
		f, err := compileField(name, spec, 1)
		if err != nil {
			return nil, err
		}
		s.fields = append(s.fields, *f)
	}
	s.required, err = requiredOf(raw, props, "json_schema")
	if err != nil {
		return nil, err
	}
	return s, nil
}

// JSON renders the caller's schema as compact JSON for the prompt.
func (s *StructuredSchema) JSON() string {
	if s == nil || s.raw == nil {
		return "{}"
	}
	b, err := json.Marshal(s.raw)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// NullObject returns every schema property set to null: the shape a caller gets
// when nothing could be determined.
func (s *StructuredSchema) NullObject() map[string]any {
	out := make(map[string]any, len(s.fields))
	for i := range s.fields {
		out[s.fields[i].Name] = nil
	}
	return out
}

// Validate reports the first required, type or enum violation in v. Null means
// "unknown": allowed for optional properties, rejected for required ones.
func (s *StructuredSchema) Validate(v map[string]any) error {
	for _, name := range s.required {
		if value, ok := v[name]; !ok || value == nil {
			return fmt.Errorf("missing required property %q", name)
		}
	}
	for i := range s.fields {
		f := &s.fields[i]
		value, ok := v[f.Name]
		if !ok || value == nil {
			continue
		}
		if err := validateField(value, f, f.Name); err != nil {
			return err
		}
	}
	return nil
}

// Normalize returns exactly the schema's properties - null where the value is
// unknown - and drops keys the schema does not declare, so a model cannot smuggle
// extra fields into the response. It validates first: a mis-typed object is an
// error, never a silent wrong shape.
func (s *StructuredSchema) Normalize(v map[string]any) (map[string]any, error) {
	out := s.NullObject()
	for i := range s.fields {
		f := &s.fields[i]
		if value, ok := v[f.Name]; ok && value != nil {
			out[f.Name] = projectValue(value, f)
		}
	}
	if err := s.Validate(out); err != nil {
		return nil, err
	}
	return out, nil
}

// projectValue keeps only the members the schema declares, so an unknown key is
// dropped at every level of nesting and not just at the top.
func projectValue(value any, f *schemaField) any {
	switch f.Type {
	case "object":
		obj, ok := value.(map[string]any)
		if !ok {
			return value
		}
		out := make(map[string]any, len(f.Props))
		for i := range f.Props {
			child := &f.Props[i]
			out[child.Name] = nil
			if cv, exists := obj[child.Name]; exists && cv != nil {
				out[child.Name] = projectValue(cv, child)
			}
		}
		return out
	case "array":
		arr, ok := value.([]any)
		if !ok {
			return value
		}
		if f.Items == nil || f.Items.Type != "object" {
			return value
		}
		out := make([]any, 0, len(arr))
		for _, item := range arr {
			if item == nil {
				out = append(out, nil)
				continue
			}
			out = append(out, projectValue(item, f.Items))
		}
		return out
	}
	return value
}

// propertiesOf reads a "properties" object, keeping the message caller-facing.
func propertiesOf(spec map[string]any, path string) (map[string]any, error) {
	raw, ok := spec["properties"]
	if !ok || raw == nil {
		return nil, fmt.Errorf("%s.properties is required", path)
	}
	props, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s.properties must be an object", path)
	}
	return props, nil
}

// requiredOf reads and checks a "required" array: every name has to be declared,
// otherwise the schema asks for a property it does not describe.
func requiredOf(spec map[string]any, props map[string]any, path string) ([]string, error) {
	raw, ok := spec["required"]
	if !ok || raw == nil {
		return nil, nil
	}
	var list []any
	switch v := raw.(type) {
	case []any:
		list = v
	case []string:
		for _, s := range v {
			list = append(list, s)
		}
	default:
		return nil, fmt.Errorf("%s.required must be an array of property names", path)
	}
	out := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, item := range list {
		name, ok := item.(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("%s.required must contain property names, got %v", path, item)
		}
		if _, declared := props[name]; !declared {
			return nil, fmt.Errorf("%s.required names %q, which is not in properties", path, name)
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out, nil
}

// compileField turns one property (or array item) into a checkable field. depth 1
// is a root property, depth 2 a member of a nested object or an array item.
func compileField(name string, spec map[string]any, depth int) (*schemaField, error) {
	path := "json_schema.properties." + name
	if name == "items" {
		path = "json_schema.items"
	}
	if depth > 2 {
		return nil, fmt.Errorf("%s: json_schema supports one level of object/array nesting", path)
	}
	if err := rejectKeywords(spec, path); err != nil {
		return nil, err
	}
	rawType, present := spec["type"]
	typ, isString := rawType.(string)
	if present && !isString {
		return nil, fmt.Errorf(`%s.type must be a single string; unions like ["string","null"] are not supported (declare one type and let unknown values be null)`, path)
	}
	typ = strings.ToLower(strings.TrimSpace(typ))
	if typ == "" {
		return nil, fmt.Errorf("%s.type is required (one of: string, number, integer, boolean, object, array)", path)
	}
	if !supportedTypes[typ] {
		return nil, fmt.Errorf("%s.type %q is not supported (one of: string, number, integer, boolean, object, array)", path, typ)
	}
	f := &schemaField{Name: name, Type: typ}
	if rawEnum, ok := spec["enum"]; ok {
		list, ok := rawEnum.([]any)
		if !ok || len(list) == 0 {
			return nil, fmt.Errorf("%s.enum must be a non-empty array", path)
		}
		if typ != "string" && typ != "number" && typ != "integer" {
			return nil, fmt.Errorf("%s.enum is only supported for string, number and integer", path)
		}
		f.Enum = list
	}
	switch typ {
	case "object":
		props, err := propertiesOf(spec, path)
		if err != nil {
			return nil, err
		}
		if len(props) == 0 {
			return nil, fmt.Errorf("%s.properties must declare at least one property", path)
		}
		for _, child := range sortedKeys(props) {
			cspec, ok := props[child].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s.properties.%s must be an object", path, child)
			}
			cf, err := compileField(child, cspec, depth+1)
			if err != nil {
				return nil, err
			}
			f.Props = append(f.Props, *cf)
		}
		req, err := requiredOf(spec, props, path)
		if err != nil {
			return nil, err
		}
		f.Required = req
	case "array":
		items, ok := spec["items"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s.items must be one object schema", path)
		}
		it, err := compileField("items", items, depth+1)
		if err != nil {
			return nil, err
		}
		f.Items = it
	}
	return f, nil
}

// rejectKeywords walks a schema fragment and refuses the keywords this server
// cannot honour.
func rejectKeywords(spec map[string]any, path string) error {
	for _, kw := range unsupportedKeywords {
		if _, ok := spec[kw]; ok {
			return fmt.Errorf("%s.%s is not supported: use plain type/properties/required/items/enum", path, kw)
		}
	}
	switch props := spec["properties"].(type) {
	case map[string]any:
		for _, name := range sortedKeys(props) {
			if child, ok := props[name].(map[string]any); ok {
				if err := rejectKeywords(child, path+".properties."+name); err != nil {
					return err
				}
			}
		}
	}
	if items, ok := spec["items"].(map[string]any); ok {
		if err := rejectKeywords(items, path+".items"); err != nil {
			return err
		}
	}
	return nil
}

func validateField(value any, f *schemaField, path string) error {
	switch f.Type {
	case "string":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("%s: expected string, got %s", path, jsonKind(value))
		}
	case "number":
		if _, ok := asNumber(value); !ok {
			return fmt.Errorf("%s: expected number, got %s", path, jsonKind(value))
		}
	case "integer":
		if n, ok := asNumber(value); !ok || n != math.Trunc(n) {
			return fmt.Errorf("%s: expected integer, got %s", path, jsonKind(value))
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s: expected boolean, got %s", path, jsonKind(value))
		}
	case "object":
		obj, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object, got %s", path, jsonKind(value))
		}
		for _, name := range f.Required {
			if child, exists := obj[name]; !exists || child == nil {
				return fmt.Errorf("%s: missing required property %q", path, name)
			}
		}
		for i := range f.Props {
			child := &f.Props[i]
			value, exists := obj[child.Name]
			if !exists || value == nil {
				continue
			}
			if err := validateField(value, child, path+"."+child.Name); err != nil {
				return err
			}
		}
	case "array":
		arr, ok := value.([]any)
		if !ok {
			return fmt.Errorf("%s: expected array, got %s", path, jsonKind(value))
		}
		for i, item := range arr {
			if item == nil {
				continue
			}
			if err := validateField(item, f.Items, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	if len(f.Enum) > 0 && !enumContains(f.Enum, value) {
		return fmt.Errorf("%s: value %v is not one of %v", path, value, f.Enum)
	}
	return nil
}

func enumContains(list []any, value any) bool {
	for _, allowed := range list {
		if sameValue(allowed, value) {
			return true
		}
	}
	return false
}

// sameValue compares enum members with decoded JSON values, where every number is
// a float64, so 1 and 1.0 are the same answer.
func sameValue(a, b any) bool {
	an, aok := asNumber(a)
	bn, bok := asNumber(b)
	if aok && bok {
		return an == bn
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// asNumber accepts every numeric representation a decoder or this package can
// produce, including the int a word count comes as.
func asNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	if _, ok := asNumber(v); ok {
		return "number"
	}
	return fmt.Sprintf("%T", v)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// StructuredDoc is the page material the JSON path works from. It is a plain
// struct rather than *Article so both paths can be tested without a fetch.
type StructuredDoc struct {
	URL           string
	Title         string
	Description   string
	Author        string
	PublishedDate string
	Language      string
	SiteName      string
	Text          string
	Markdown      string
	// Links are the page's absolute hrefs from the HTML. They are preferred over
	// the Markdown, where the cleanup layer has already removed link syntax.
	Links []string
}

// LLMClient is the slice of llm.Client the JSON path needs, so tests can drive
// the model branch offline.
type LLMClient interface {
	Chat(ctx context.Context, messages []llm.Message, opts llm.Options) (string, int, error)
}

// StructuredConfig configures the JSON path of /extract.
//
// Client nil (or an empty APIKey) means the deterministic path only - a complete,
// supported deployment, not a degraded one. Pass nil, never a nil *llm.Client:
// a nil pointer inside the interface would look like a configured model.
type StructuredConfig struct {
	Client   LLMClient
	APIKey   string
	Timeout  time.Duration // one model call; 0 = 20s
	MaxChars int           // page characters sent to the model; 0 = MaxStructuredChars
	Logger   *slog.Logger
}

// StructuredExtractor turns one extracted page into a schema-shaped object, via
// the model when one is configured and via a local field table otherwise.
type StructuredExtractor struct {
	client   LLMClient
	timeout  time.Duration
	maxChars int
	log      *slog.Logger
}

// NewStructuredExtractor builds the JSON path. A client without an API key is
// ignored: the deterministic path needs no credential, and a half-configured
// endpoint must not turn every extraction into a timeout.
func NewStructuredExtractor(cfg StructuredConfig) *StructuredExtractor {
	e := &StructuredExtractor{client: cfg.Client, timeout: cfg.Timeout, maxChars: cfg.MaxChars, log: cfg.Logger}
	if e.timeout <= 0 {
		e.timeout = defaultStructuredTimeout
	}
	if e.maxChars <= 0 {
		e.maxChars = MaxStructuredChars
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		e.client = nil
	}
	return e
}

// Mode reports the path a request takes when nothing fails.
func (e *StructuredExtractor) Mode() string {
	if e != nil && e.client != nil {
		return ModeLLM
	}
	return ModeDeterministic
}

// Extract returns one object holding every property of schema - null when the
// value is unknown - plus the path that produced it. A model failure of any kind
// (unreachable, invalid JSON twice, wrong types) falls back to the deterministic
// table, so a caller always gets the documented shape instead of an error.
func (e *StructuredExtractor) Extract(ctx context.Context, doc StructuredDoc, schema *StructuredSchema, prompt string) (map[string]any, string) {
	if schema == nil {
		return nil, ModeDeterministic
	}
	if e != nil && e.client != nil {
		obj, err := e.extractWithLLM(ctx, doc, schema, prompt)
		if err == nil {
			return obj, ModeLLM
		}
		e.debug("structured extraction fell back to the deterministic table",
			"url", doc.URL, "error", err)
	}
	obj, err := schema.Normalize(deterministicFields(doc, schema))
	if err != nil {
		// Unreachable in theory: the table only writes values it type-checks. If
		// it ever happens, nulls beat a 500 for a request the page did answer.
		e.debug("deterministic extraction violated the schema", "url", doc.URL, "error", err)
		return schema.NullObject(), ModeDeterministic
	}
	return obj, ModeDeterministic
}

// extractWithLLM asks the model, parses, validates and retries once with the
// complaint attached. A small model usually fixes a fence or a missing key when
// it is told exactly what was wrong; a second failure is the caller's cue to use
// the deterministic table.
func (e *StructuredExtractor) extractWithLLM(ctx context.Context, doc StructuredDoc, schema *StructuredSchema, prompt string) (map[string]any, error) {
	msgs := []llm.Message{
		{Role: "system", Content: structuredSystemPrompt},
		{Role: "user", Content: buildStructuredPrompt(doc, schema, prompt, e.maxChars)},
	}
	// Thinking off and temperature 0: this is transcription, not reasoning, and a
	// deterministic answer is what the schema promises.
	noThink := false
	opts := llm.Options{Thinking: &noThink, Temperature: 0, MaxTokens: structuredMaxTokens}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, e.timeout)
		content, _, err := e.client.Chat(callCtx, msgs, opts)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("llm: %w", err)
		}
		obj, err := decodeStructured(content, schema)
		if err == nil {
			return obj, nil
		}
		lastErr = err
		msgs = append(msgs,
			llm.Message{Role: "assistant", Content: content},
			llm.Message{Role: "user", Content: "That answer was rejected: " + err.Error() +
				". Reply with JSON only, with every schema property present and null for unknown values."},
		)
	}
	return nil, lastErr
}

func decodeStructured(content string, schema *StructuredSchema) (map[string]any, error) {
	raw, err := llm.ExtractJSON(content)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("answer is not a JSON object: %w", err)
	}
	return schema.Normalize(obj)
}

// buildStructuredPrompt puts the schema, the optional instruction and the page in
// one user message: the page can be long, and a second message would only add
// tokens without adding context.
func buildStructuredPrompt(doc StructuredDoc, schema *StructuredSchema, prompt string, maxChars int) string {
	var b strings.Builder
	b.WriteString("Page URL: ")
	b.WriteString(doc.URL)
	b.WriteString("\n")
	if title := strings.TrimSpace(doc.Title); title != "" {
		b.WriteString("Page title: ")
		b.WriteString(title)
		b.WriteString("\n")
	}
	if instr := strings.TrimSpace(prompt); instr != "" {
		b.WriteString("\nInstruction: ")
		b.WriteString(truncateRunes(instr, MaxExtractPromptRunes))
		b.WriteString("\n")
	}
	b.WriteString("\nSchema:\n")
	b.WriteString(schema.JSON())
	b.WriteString("\n\nPage content (markdown):\n")
	body := doc.Markdown
	if strings.TrimSpace(body) == "" {
		body = doc.Text
	}
	b.WriteString(truncateRunes(body, maxChars))
	return b.String()
}

// deterministicFields fills the properties this table knows and null for the
// rest; DOCS.md carries the same table for callers.
//
//	property (aliases, case and separators ignored) value
//	title, headline                            <title>, og:title or h1
//	url, link, source_url                      the requested URL
//	description, excerpt, meta_description     meta description / readability excerpt
//	author, byline                             meta author / JSON-LD author, via readability
//	published_date, date, publication_date     article:published_time, JSON-LD datePublished, <time datetime>
//	language, lang, locale                     <html lang>, content-language, og:locale
//	site_name, site                            og:site_name, via readability
//	word_count, words                          whitespace words in the readable text
//	links, urls, hrefs (array of strings)      absolute hrefs from the page HTML (Markdown
//	                                          fallback), deduplicated, max 20
//	summary, abstract                          first ~240 characters of the readable text
//
// Anything else is null, and a value whose declared type cannot hold it is null
// too (asking for "title" as a number gets null, not a coerced string).
func deterministicFields(doc StructuredDoc, schema *StructuredSchema) map[string]any {
	values := doc.table()
	out := schema.NullObject()
	for i := range schema.fields {
		f := &schema.fields[i]
		canonical := canonicalField(f.Name)
		if canonical == "" {
			continue
		}
		value, ok := values[canonical]
		if !ok || value == nil {
			continue
		}
		if coerced, ok := coerceField(value, f); ok {
			out[f.Name] = coerced
		}
	}
	return out
}

// table resolves every canonical field once per page; fields the page does not
// carry are absent rather than empty, so an empty string never becomes a value.
func (d StructuredDoc) table() map[string]any {
	text := strings.TrimSpace(d.Text)
	if text == "" {
		text = strings.TrimSpace(stripMarkdown(d.Markdown))
	}
	values := map[string]any{}
	set := func(name, value string) {
		if strings.TrimSpace(value) != "" {
			values[name] = strings.TrimSpace(value)
		}
	}
	set("title", d.Title)
	set("url", d.URL)
	set("description", d.Description)
	set("author", d.Author)
	set("published_date", d.PublishedDate)
	set("language", d.Language)
	set("site_name", d.SiteName)
	if words := len(strings.Fields(text)); words > 0 {
		values["word_count"] = words
	}
	if summary := summarize(text, summaryChars); summary != "" {
		values["summary"] = summary
	}
	if links := d.linkList(); len(links) > 0 {
		values["links"] = links
	}
	return values
}

// linkList prefers the hrefs collected from the HTML; the Markdown parser is the
// fallback for pages that were cached before links were collected.
func (d StructuredDoc) linkList() []any {
	src := d.Links
	if len(src) == 0 {
		return markdownLinks(d.Markdown, d.URL, maxLinks)
	}
	out := make([]any, 0, len(src))
	for _, link := range src {
		if strings.TrimSpace(link) == "" {
			continue
		}
		out = append(out, link)
		if len(out) >= maxLinks {
			break
		}
	}
	return out
}

// canonicalField maps a property name to the deterministic field it fills.
func canonicalField(name string) string {
	switch normalizeName(name) {
	case "title", "headline", "pagetitle", "ogtitle":
		return "title"
	case "url", "link", "sourceurl", "href", "canonicalurl":
		return "url"
	case "description", "desc", "excerpt", "metadescription", "ogdescription":
		return "description"
	case "author", "byline", "writtenby", "authorname":
		return "author"
	case "publisheddate", "publicationdate", "publishdate", "datepublished", "published", "date":
		return "published_date"
	case "language", "lang", "locale", "inlanguage":
		return "language"
	case "sitename", "site", "ogsitename":
		return "site_name"
	case "wordcount", "words":
		return "word_count"
	case "links", "hrefs", "urls":
		return "links"
	case "summary", "abstract", "tldr":
		return "summary"
	}
	return ""
}

// normalizeName lowercases and drops separators so published_date, publishedDate
// and "Published Date" are the same property.
func normalizeName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// coerceField keeps a deterministic value only when the declared type can hold
// it and any enum still matches; otherwise the caller gets null.
func coerceField(value any, f *schemaField) (any, bool) {
	var out any
	switch f.Type {
	case "string":
		if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
			out = s
		}
	case "number", "integer":
		if n, ok := asNumber(value); ok {
			out = n
		}
	case "boolean":
		if b, ok := value.(bool); ok {
			out = b
		}
	case "array":
		arr, ok := value.([]any)
		if !ok || len(arr) == 0 {
			return nil, false
		}
		// Only an array of strings has a deterministic source (links).
		if f.Items == nil || f.Items.Type != "string" {
			return nil, false
		}
		out = arr
	}
	if out == nil {
		return nil, false
	}
	if len(f.Enum) > 0 && !enumContains(f.Enum, out) {
		return nil, false
	}
	return out, true
}

// summarize keeps the first limit characters of the text, cut at a word boundary
// when that does not lose most of it.
func summarize(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	cut := string([]rune(text)[:limit])
	if i := strings.LastIndexByte(cut, ' '); i > limit/2 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut) + "..."
}

// markdownLinks pulls the hrefs out of the page Markdown, resolving relative ones
// against the page so a caller never receives a link it cannot open.
func markdownLinks(md, pageURL string, limit int) []any {
	var base *url.URL
	if pageURL != "" {
		base, _ = url.Parse(pageURL)
	}
	seen := make(map[string]struct{}, limit)
	out := make([]any, 0, limit)
	for _, m := range reMarkdownLink.FindAllStringSubmatch(md, -1) {
		if m[1] == "!" {
			continue
		}
		href := strings.TrimSpace(m[2])
		if href == "" || strings.HasPrefix(href, "#") {
			continue
		}
		ref, err := url.Parse(href)
		if err != nil {
			continue
		}
		abs := ref.String()
		if base != nil {
			abs = base.ResolveReference(ref).String()
		}
		if !strings.HasPrefix(abs, "http://") && !strings.HasPrefix(abs, "https://") {
			continue
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// truncateRunes cuts s to n characters without splitting a multi-byte rune.
func truncateRunes(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func (e *StructuredExtractor) debug(msg string, args ...any) {
	if e != nil && e.log != nil {
		e.log.Debug(msg, args...)
	}
}
