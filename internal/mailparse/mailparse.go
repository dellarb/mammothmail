package mailparse

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Address struct{ Name, Address string }
type Attachment struct {
	Filename, ContentType, ContentID string
	Content                          []byte
	Size                             int64
	PartIndex                        int
	// PartPath is the IMAP-style MIME part path ("1.2") of this attachment,
	// when the message was parsed as MIME. It addresses the same part for a
	// structural BODY.PEEK[path] fetch, so a remote message's attachment can be
	// streamed without the body being archived. Empty when unknown.
	PartPath string
}
type Parsed struct {
	RFCMessageID, InReplyTo string
	References              []string
	From                    Address
	To, CC, BCC             []string
	ReplyTo                 []string
	Subject, Text, HTML     string
	Date                    time.Time
	Attachments             []Attachment
}

// Limits bounds MIME traversal. A zero field falls back to the package
// default, so callers that do not supply limits keep the fixed behavior.
type Limits struct {
	MaxDepth int
	MaxParts int
	// MaxHeaderLines and MaxHeaderBytes bound the top-level header block,
	// which the standard library reads in full before any MIME bound applies.
	MaxHeaderLines int
	MaxHeaderBytes int
}

func (l Limits) headerLines() int {
	if l.MaxHeaderLines > 0 {
		return l.MaxHeaderLines
	}
	return maxHeaderLines
}

func (l Limits) headerBytes() int {
	if l.MaxHeaderBytes > 0 {
		return l.MaxHeaderBytes
	}
	return maxHeaderBytes
}

// headerGuard wraps the message reader and fails the read once the header
// block (everything before the first blank line) exceeds its line or byte
// budget. After the blank line it passes bytes through untouched.
type headerGuard struct {
	r        io.Reader
	maxLines int
	maxBytes int
	lines    int
	bytes    int
	lineLen  int
	done     bool
	err      error
}

func (g *headerGuard) Read(p []byte) (int, error) {
	if g.err != nil {
		return 0, g.err
	}
	n, err := g.r.Read(p)
	if g.done {
		return n, err
	}
	for i := 0; i < n; i++ {
		c := p[i]
		g.bytes++
		if g.bytes > g.maxBytes {
			g.err = errHeaderTooLarge
			return i, g.err
		}
		switch c {
		case '\n':
			if g.lineLen == 0 {
				g.done = true
				return n, err
			}
			g.lines++
			if g.lines > g.maxLines {
				g.err = errTooManyHeaderLines
				return i, g.err
			}
			g.lineLen = 0
		case '\r':
		default:
			g.lineLen++
		}
	}
	return n, err
}

var (
	errHeaderTooLarge     = errors.New("message header too large")
	errTooManyHeaderLines = errors.New("too many header lines")
)

// readMessage reads the header block under the header bounds. The returned
// errors start with a stable prefix so ingest paths can classify them as
// permanent.
func readMessage(r io.Reader, limits Limits) (*mail.Message, error) {
	g := &headerGuard{r: r, maxLines: limits.headerLines(), maxBytes: limits.headerBytes()}
	msg, err := mail.ReadMessage(bufio.NewReader(g))
	if err != nil && g.err != nil {
		return nil, g.err
	}
	return msg, err
}

func (l Limits) depth() int {
	if l.MaxDepth > 0 {
		return l.MaxDepth
	}
	return maxMIMEDepth
}

func (l Limits) parts() int {
	if l.MaxParts > 0 {
		return l.MaxParts
	}
	return maxMIMEParts
}

func resolveLimits(in []Limits) Limits {
	if len(in) > 0 {
		return in[0]
	}
	return Limits{}
}

func ParseFile(path string, limits ...Limits) (Parsed, error) {
	f, err := os.Open(path)
	if err != nil {
		return Parsed{}, err
	}
	defer f.Close()
	lim := resolveLimits(limits)
	msg, err := readMessage(f, lim)
	if err != nil {
		return Parsed{}, err
	}
	return parseMessage(msg, lim)
}

// ParseBytes parses an in-memory RFC5322 message. It is the byte-slice analogue of
// ParseFile, used by paths that hold a bounded transient body in memory (for
// example classifying one remote arrival that was fetched to a bounded buffer)
// rather than a file on disk.
func ParseBytes(raw []byte, limits ...Limits) (Parsed, error) {
	lim := resolveLimits(limits)
	msg, err := readMessage(bytes.NewReader(raw), lim)
	if err != nil {
		return Parsed{}, err
	}
	return parseMessage(msg, lim)
}
func parseMessage(msg *mail.Message, limits Limits) (Parsed, error) {
	var p Parsed
	p.Subject = decodeHeader(msg.Header.Get("Subject"))
	p.RFCMessageID = strings.TrimSpace(msg.Header.Get("Message-Id"))
	p.InReplyTo = strings.TrimSpace(msg.Header.Get("In-Reply-To"))
	p.References = strings.Fields(msg.Header.Get("References"))
	if a, err := headerAddressParser.Parse(msg.Header.Get("From")); err == nil {
		p.From = Address{Name: a.Name, Address: strings.ToLower(a.Address)}
	}
	p.To = parseAddressList(msg.Header, "To")
	p.CC = parseAddressList(msg.Header, "Cc")
	p.BCC = parseAddressList(msg.Header, "Bcc")
	if msg.Header.Get("Reply-To") != "" {
		p.ReplyTo = parseAddressList(msg.Header, "Reply-To")
	}
	if d, err := msg.Header.Date(); err == nil {
		p.Date = d.UTC()
	} else {
		p.Date = time.Now().UTC()
	}
	state := parseState{}
	if err := walkMIME(textproto.MIMEHeader(msg.Header), msg.Body, state.collect, limits); err != nil {
		return Parsed{}, err
	}
	p.Text = strings.TrimSpace(strings.Join(state.text, "\n\n"))
	p.HTML = strings.Join(state.html, "\n")
	p.Attachments = state.attachments
	return p, nil
}
func parseAddressList(h mail.Header, key string) []string {
	a, err := headerAddressParser.ParseList(h.Get(key))
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, len(a))
	for _, v := range a {
		out = append(out, strings.ToLower(v.Address))
	}
	return out
}

// headerDecoder decodes RFC 2047 encoded-words in headers. It shares
// convertCharset with the body decoder so a charset accepted in a body part is
// also accepted in a header. Without this, an unhandled charset (notably the
// Windows-1252 labels Outlook emits) makes DecodeHeader fail and the whole
// header is lost; for a control reply that meant the approval token never
// reached the control handler and the reply was delivered as ordinary mail.
var headerDecoder = mime.WordDecoder{
	CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
		b, err := io.ReadAll(io.LimitReader(input, 1<<20))
		if err != nil {
			return nil, err
		}
		return bytes.NewReader(convertCharset(b, charset)), nil
	},
}

// headerAddressParser parses address headers (From, To, Cc) with the shared
// decoder so encoded display names in a non-default charset decode consistently
// with the subject. The address itself is ASCII and never affected.
var headerAddressParser = mail.AddressParser{WordDecoder: &headerDecoder}

// decodeHeader decodes an RFC 2047 header value. It falls back to the raw
// value when the decoder cannot make sense of it, so an encoded-word with an
// unknown charset is never silently reduced to an empty string. The control
// markers are ASCII and Q-encoding leaves them literal, so the raw fallback
// still preserves a token for control detection.
func decodeHeader(raw string) string {
	decoded, err := headerDecoder.DecodeHeader(raw)
	if err != nil {
		return raw
	}
	return decoded
}

// Limits bound malicious or pathological MIME so parsing stays bounded in
// memory and time.
const (
	maxMIMEDepth = 8
	maxMIMEParts = 256
	// Header block bounds: far above real mail (tens of headers, a few KiB)
	// but small enough that parsing a hostile block stays cheap.
	maxHeaderLines = 1000
	maxHeaderBytes = 1 << 20
)

// partInfo is the shared classification of one leaf MIME part.
type partInfo struct {
	Media, Filename, ContentID, Transfer string
	Params                               map[string]string
	IsAttachment                         bool
	// PartPath is the IMAP-style MIME part path of this leaf (1-based child
	// indices from the root, e.g. [1,2]); empty for a non-multipart top-level
	// leaf. It is set by the walker and ignored by callers that do not need it.
	PartPath []int
}

type walker struct {
	fn         func(partInfo, io.Reader) error
	depth      int
	parts      int
	maxDepth   int
	maxParts   int
	submission bool
	path       []int
}

// walkMIME performs one bounded traversal of a MIME entity. Container parts are
// recursed; every leaf part is passed to fn with its metadata and a reader at
// the undecoded content. Parsing and extraction share this so their attachment
// ordering and classification can never diverge.
func walkMIME(h textproto.MIMEHeader, r io.Reader, fn func(partInfo, io.Reader) error, limits Limits) error {
	w := &walker{fn: fn, maxDepth: limits.depth(), maxParts: limits.parts()}
	return w.walk(h, r)
}

func (w *walker) walk(h textproto.MIMEHeader, r io.Reader) error {
	w.depth++
	defer func() { w.depth-- }()
	if w.depth > w.maxDepth {
		return fmt.Errorf("mime nesting too deep")
	}
	w.parts++
	if w.parts > w.maxParts {
		return fmt.Errorf("too many mime parts")
	}
	if w.submission && (h.Get("Content-Id") != "" || h.Get("Content-Location") != "") {
		return fmt.Errorf("inline MIME content is unsupported")
	}
	ct := h.Get("Content-Type")
	if ct == "" {
		ct = "text/plain"
	}
	media, params, err := mime.ParseMediaType(ct)
	if err != nil {
		if w.submission {
			return err
		}
		media = "application/octet-stream"
		params = map[string]string{}
	}
	if strings.HasPrefix(strings.ToLower(media), "multipart/") {
		if w.submission && media != "multipart/mixed" && media != "multipart/alternative" {
			return fmt.Errorf("unsupported multipart type")
		}
		boundary := params["boundary"]
		if boundary == "" {
			return fmt.Errorf("multipart without boundary")
		}
		mr := multipart.NewReader(r, boundary)
		// Children of a multipart are numbered from 1 within the enclosing path,
		// matching the IMAP BODY[section] part path so an extracted attachment's
		// path can be reused verbatim in a BODY.PEEK[path] fetch.
		child := 0
		for {
			next := mr.NextPart
			if w.submission {
				next = mr.NextRawPart
			}
			part, err := next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			child++
			w.path = append(w.path, child)
			err = w.walk(part.Header, part)
			w.path = w.path[:len(w.path)-1]
			part.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	disp, dparams, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	filename := dparams["filename"]
	if filename == "" {
		filename = params["name"]
	}
	// A leaf directly under the message (no enclosing multipart) is body section
	// 1 in IMAP, so give it that path; multipart children already carry theirs.
	path := append([]int(nil), w.path...)
	if len(path) == 0 {
		path = []int{1}
	}
	info := partInfo{
		Media:     media,
		Params:    params,
		Filename:  filename,
		ContentID: strings.Trim(h.Get("Content-Id"), "<> "),
		Transfer:  h.Get("Content-Transfer-Encoding"),
		PartPath:  path,
		IsAttachment: strings.EqualFold(disp, "attachment") || filename != "" ||
			(!strings.HasPrefix(strings.ToLower(media), "text/") && media != "message/rfc822"),
	}
	if w.submission && info.IsAttachment && strings.EqualFold(disp, "inline") {
		return fmt.Errorf("inline MIME content is unsupported")
	}
	return w.fn(info, r)
}

type parseState struct {
	text, html     []string
	attachments    []Attachment
	nextAttachment int
}

func (s *parseState) collect(info partInfo, r io.Reader) error {
	r = decodeTransfer(info.Transfer, r)
	if info.IsAttachment {
		s.nextAttachment++
		n, err := io.Copy(io.Discard, r)
		if err != nil {
			return err
		}
		s.attachments = append(s.attachments, Attachment{Filename: safeFilename(info.Filename, s.nextAttachment, info.Media), ContentType: info.Media, ContentID: info.ContentID, Size: n, PartIndex: s.nextAttachment, PartPath: partPathString(info.PartPath)})
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(r, 10<<20))
	if err != nil {
		return err
	}
	body = convertCharset(body, info.Params["charset"])
	switch strings.ToLower(info.Media) {
	case "text/plain":
		s.text = append(s.text, string(body))
	case "text/html":
		s.html = append(s.html, string(body))
	}
	return nil
}
func SafeAttachmentFilename(name string, index int, media string) string {
	return safeFilename(name, index, media)
}

func safeFilename(name string, index int, media string) string {
	name = filepath.Base(strings.TrimSpace(name))
	if name != "" && name != "." {
		return name
	}
	ext := ""
	if exts, _ := mime.ExtensionsByType(media); len(exts) > 0 {
		ext = exts[0]
	}
	return fmt.Sprintf("attachment-%d%s", index, ext)
}
func decodeTransfer(enc string, r io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	default:
		return r
	}
}
func convertCharset(b []byte, label string) []byte {
	label = strings.TrimSpace(strings.ToLower(label))
	if label == "" || label == "utf-8" || label == "us-ascii" {
		return b
	}
	switch label {
	case "iso-8859-1", "latin1", "latin-1":
		r := make([]rune, len(b))
		for i, v := range b {
			r[i] = rune(v)
		}
		return []byte(string(r))
	case "windows-1252", "cp1252":
		r := make([]rune, 0, len(b))
		for _, v := range b {
			if v >= 0x80 && v <= 0x9f {
				r = append(r, windows1252Rune(v))
			} else {
				r = append(r, rune(v))
			}
		}
		return []byte(string(r))
	default:
		return b
	}
}
func windows1252Rune(b byte) rune {
	table := map[byte]rune{0x80: '€', 0x82: '‚', 0x83: 'ƒ', 0x84: '„', 0x85: '…', 0x86: '†', 0x87: '‡', 0x88: 'ˆ', 0x89: '‰', 0x8a: 'Š', 0x8b: '‹', 0x8c: 'Œ', 0x8e: 'Ž', 0x91: '‘', 0x92: '’', 0x93: '“', 0x94: '”', 0x95: '•', 0x96: '–', 0x97: '—', 0x98: '˜', 0x99: '™', 0x9a: 'š', 0x9b: '›', 0x9c: 'œ', 0x9e: 'ž', 0x9f: 'Ÿ'}
	if r, ok := table[b]; ok {
		return r
	}
	return rune(b)
}

// errWalkStop lets a callback end the traversal early once its target is found.
var errWalkStop = errors.New("mime walk stopped")

func ExtractAttachment(path string, index int, w io.Writer, limits ...Limits) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	msg, err := mail.ReadMessage(bufio.NewReader(f))
	if err != nil {
		return err
	}
	target := 0
	found := false
	err = walkMIME(textproto.MIMEHeader(msg.Header), msg.Body, func(info partInfo, r io.Reader) error {
		if !info.IsAttachment {
			return nil
		}
		target++
		if target != index {
			return nil
		}
		if _, err := io.Copy(w, decodeTransfer(info.Transfer, r)); err != nil {
			return err
		}
		found = true
		return errWalkStop
	}, resolveLimits(limits))
	if err != nil && !errors.Is(err, errWalkStop) {
		return err
	}
	if !found {
		return fmt.Errorf("attachment not found")
	}
	return nil
}

// ExtractAllAttachments extracts every attachment in one traversal. The
// callback must consume the reader before returning.
func ExtractAllAttachments(path string, fn func(Attachment, io.Reader) error, limits ...Limits) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	msg, err := mail.ReadMessage(bufio.NewReader(f))
	if err != nil {
		return err
	}
	target := 0
	return walkMIME(textproto.MIMEHeader(msg.Header), msg.Body, func(info partInfo, r io.Reader) error {
		if !info.IsAttachment {
			return nil
		}
		target++
		meta := Attachment{Filename: safeFilename(info.Filename, target, info.Media), ContentType: info.Media, ContentID: info.ContentID, PartIndex: target, PartPath: partPathString(info.PartPath)}
		return fn(meta, decodeTransfer(info.Transfer, r))
	}, resolveLimits(limits))
}

// partPathString renders a MIME part path as the dotted IMAP form ("1.2").
func partPathString(path []int) string {
	if len(path) == 0 {
		return ""
	}
	parts := make([]string, len(path))
	for i, n := range path {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ".")
}

// HasControlChars reports whether s contains a CR, LF, or another C0/DEL
// control character. Header values must never contain them: they enable MIME
// header injection (smuggling extra headers or body content into a message).
func HasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// boundaryFor derives a MIME boundary from a message id. MIME boundary tokens
// must not contain characters such as '@', '<' or '>'.
func boundaryFor(prefix, messageID string) string {
	return prefix + strings.Trim(strings.ReplaceAll(messageID, "@", "_"), "<>")
}

// validateHeaderField rejects values that would break out of a single header
// line. It is a defense-in-depth companion to address validation at the API
// boundary.
func validateHeaderField(name, value string) error {
	if HasControlChars(value) {
		return fmt.Errorf("%s contains control characters", name)
	}
	return nil
}

// MaxReplyTo bounds the Reply-To list on one message. Real mail uses one
// address; the cap only stops an unbounded header.
const MaxReplyTo = 5

// CleanReplyTo validates and normalizes a per-message Reply-To list. It is
// stricter than recipient cleaning: every entry must parse as an address,
// because a malformed value would be written verbatim into a header recipients
// act on. Reply-To is not an authenticated identity, so no sender-ownership
// check applies. The result is lowercased, de-duplicated and never nil.
//
// Addresses whose local part needs quoting ('"john doe"@example.com') are
// rejected: the bare addr-spec is passed on as-is (MIME header, provider APIs,
// re-validation of stored drafts), and unquoted it would no longer parse.
func CleanReplyTo(in []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, v := range in {
		// Only blanks are trimmed before the control-character check, so a
		// leading or trailing CR/LF is rejected rather than silently stripped.
		v = strings.Trim(v, " \t")
		if HasControlChars(v) {
			return nil, fmt.Errorf("reply-to address contains control characters")
		}
		if v == "" {
			continue
		}
		a, err := mail.ParseAddress(v)
		if err != nil {
			return nil, fmt.Errorf("invalid reply-to address %q", v)
		}
		addr := strings.ToLower(a.Address)
		if (&mail.Address{Address: addr}).String() != "<"+addr+">" {
			return nil, fmt.Errorf("reply-to address %q needs a quoted local part, which is not supported", v)
		}
		if !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
	if len(out) > MaxReplyTo {
		return nil, fmt.Errorf("at most %d reply-to addresses are allowed", MaxReplyTo)
	}
	return out, nil
}

// BuildMessage renders a transmitted message ready to hand to a provider or an
// SMTP envelope. Bcc recipients are deliberately NOT written into the MIME:
// they travel only in the envelope, so recipients never see each other's
// addresses. Use BuildDraftMessage for content stored as a draft instead.
//
// replyTo, when non-empty, is written as the Reply-To header. It is not an
// authenticated identity, so it needs no sending-domain ownership.
func BuildMessage(from Address, to, cc, bcc, replyTo []string, subject, text, html, messageID, inReplyTo string, refs []string, date time.Time, attachments []Attachment) ([]byte, error) {
	return buildMessage(from, to, cc, bcc, replyTo, subject, text, html, messageID, inReplyTo, refs, date, attachments, false)
}

// BuildDraftMessage renders a message for storage as a draft (for example a
// remote-Drafts handoff). Unlike BuildMessage it INCLUDES the Bcc header: a
// draft is a self-contained message a human or editor later sends from their own
// client, where no Mammoth Mail envelope exists, so the Bcc recipients must travel
// with the stored draft. Do NOT use this to transmit mail.
func BuildDraftMessage(from Address, to, cc, bcc, replyTo []string, subject, text, html, messageID, inReplyTo string, refs []string, date time.Time, attachments []Attachment) ([]byte, error) {
	return buildMessage(from, to, cc, bcc, replyTo, subject, text, html, messageID, inReplyTo, refs, date, attachments, true)
}

func buildMessage(from Address, to, cc, bcc, replyTo []string, subject, text, html, messageID, inReplyTo string, refs []string, date time.Time, attachments []Attachment, includeBcc bool) ([]byte, error) {
	if err := validateHeaderField("from name", from.Name); err != nil {
		return nil, err
	}
	if err := validateHeaderField("from address", from.Address); err != nil {
		return nil, err
	}
	for _, addr := range to {
		if err := validateHeaderField("to address", addr); err != nil {
			return nil, err
		}
	}
	for _, addr := range cc {
		if err := validateHeaderField("cc address", addr); err != nil {
			return nil, err
		}
	}
	for _, addr := range bcc {
		if err := validateHeaderField("bcc address", addr); err != nil {
			return nil, err
		}
	}
	for _, addr := range replyTo {
		if err := validateHeaderField("reply-to address", addr); err != nil {
			return nil, err
		}
	}
	for _, value := range append([]string{messageID, inReplyTo}, refs...) {
		if err := validateHeaderField("message reference", value); err != nil {
			return nil, err
		}
	}
	var b bytes.Buffer
	w := bufio.NewWriter(&b)
	fromHeader := from.Address
	if from.Name != "" {
		fromHeader = (&mail.Address{Name: from.Name, Address: from.Address}).String()
	}
	fmt.Fprintf(w, "From: %s\r\n", fromHeader)
	fmt.Fprintf(w, "To: %s\r\n", strings.Join(to, ", "))
	if len(cc) > 0 {
		fmt.Fprintf(w, "Cc: %s\r\n", strings.Join(cc, ", "))
	}
	// BCC recipients are deliberately NOT written into a transmitted message's
	// MIME: they travel only in the provider/SMTP envelope so recipients never
	// see each other's addresses. A message stored as a draft (includeBcc) has no
	// envelope, so its Bcc is written so the draft remains sendable as reviewed.
	if includeBcc && len(bcc) > 0 {
		fmt.Fprintf(w, "Bcc: %s\r\n", strings.Join(bcc, ", "))
	}
	if len(replyTo) > 0 {
		fmt.Fprintf(w, "Reply-To: %s\r\n", strings.Join(replyTo, ", "))
	}
	fmt.Fprintf(w, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(w, "Date: %s\r\n", date.Format(time.RFC1123Z))
	fmt.Fprintf(w, "Message-ID: %s\r\n", messageID)
	if inReplyTo != "" {
		fmt.Fprintf(w, "In-Reply-To: %s\r\n", inReplyTo)
	}
	if len(refs) > 0 {
		fmt.Fprintf(w, "References: %s\r\n", strings.Join(refs, " "))
	}
	fmt.Fprint(w, "MIME-Version: 1.0\r\n")
	if len(attachments) == 0 {
		if html == "" {
			fmt.Fprint(w, "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
			qw := quotedprintable.NewWriter(w)
			_, _ = qw.Write([]byte(text))
			_ = qw.Close()
			_ = w.Flush()
			return b.Bytes(), nil
		}
		boundary := boundaryFor("=_mmm_", messageID)
		fmt.Fprintf(w, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)
		fmt.Fprintf(w, "--%s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", boundary)
		qw := quotedprintable.NewWriter(w)
		_, _ = qw.Write([]byte(text))
		_ = qw.Close()
		fmt.Fprintf(w, "\r\n--%s\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", boundary)
		qw = quotedprintable.NewWriter(w)
		_, _ = qw.Write([]byte(html))
		_ = qw.Close()
		fmt.Fprintf(w, "\r\n--%s--\r\n", boundary)
		_ = w.Flush()
		return b.Bytes(), nil
	}
	outerBoundary := boundaryFor("=_mmm_mix_", messageID)
	fmt.Fprintf(w, "Content-Type: multipart/mixed; boundary=%q\r\n\r\n", outerBoundary)
	if err := w.Flush(); err != nil {
		return nil, err
	}
	outer := multipart.NewWriter(&b)
	if err := outer.SetBoundary(outerBoundary); err != nil {
		return nil, err
	}
	if html != "" {
		altBoundary := boundaryFor("=_mmm_alt_", messageID)
		h := textproto.MIMEHeader{}
		h.Set("Content-Type", fmt.Sprintf("multipart/alternative; boundary=%q", altBoundary))
		part, err := outer.CreatePart(h)
		if err != nil {
			return nil, err
		}
		alt := multipart.NewWriter(part)
		if err = alt.SetBoundary(altBoundary); err != nil {
			return nil, err
		}
		if err = writeTextPart(alt, "text/plain; charset=utf-8", text); err != nil {
			return nil, err
		}
		if err = writeTextPart(alt, "text/html; charset=utf-8", html); err != nil {
			return nil, err
		}
		if err = alt.Close(); err != nil {
			return nil, err
		}
	} else if err := writeTextPart(outer, "text/plain; charset=utf-8", text); err != nil {
		return nil, err
	}
	for index, attachment := range attachments {
		filename := safeFilename(attachment.Filename, index+1, attachment.ContentType)
		contentType := attachment.ContentType
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Type", mime.FormatMediaType(contentType, map[string]string{"name": filename}))
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
		h.Set("Content-Transfer-Encoding", "base64")
		if attachment.ContentID != "" {
			h.Set("Content-ID", "<"+strings.Trim(attachment.ContentID, "<>")+">")
		}
		part, err := outer.CreatePart(h)
		if err != nil {
			return nil, err
		}
		// 57 input bytes encode to one MIME-safe 76-character line.
		var line [78]byte
		for content := attachment.Content; len(content) > 0; {
			n := min(57, len(content))
			size := base64.StdEncoding.EncodedLen(n)
			base64.StdEncoding.Encode(line[:size], content[:n])
			line[size], line[size+1] = '\r', '\n'
			if _, err = part.Write(line[:size+2]); err != nil {
				return nil, err
			}
			content = content[n:]
		}
	}
	if err := outer.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func writeTextPart(w *multipart.Writer, contentType, body string) error {
	h := textproto.MIMEHeader{}
	h.Set("Content-Type", contentType)
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	part, err := w.CreatePart(h)
	if err != nil {
		return err
	}
	qw := quotedprintable.NewWriter(part)
	if _, err = qw.Write([]byte(body)); err != nil {
		return err
	}
	return qw.Close()
}
