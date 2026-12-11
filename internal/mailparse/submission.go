package mailparse

import (
	"fmt"
	"io"
	"net/textproto"
	"strings"
	"unicode/utf8"
)

// ParseSubmission decodes the content the application can represent as a send
// or draft. The caller bounds the total wire size before parsing.
func ParseSubmission(r io.Reader) (Parsed, error) {
	limits := Limits{}
	msg, err := readMessage(r, limits)
	if err != nil {
		return Parsed{}, err
	}
	from, err := headerAddressParser.Parse(msg.Header.Get("From"))
	if err != nil || len(msg.Header["From"]) != 1 || len(msg.Header["Sender"]) != 0 {
		return Parsed{}, fmt.Errorf("a single From address is required")
	}
	p := Parsed{From: Address{Name: from.Name, Address: strings.ToLower(from.Address)}, Subject: decodeHeader(msg.Header.Get("Subject"))}
	for _, field := range []struct {
		name string
		out  *[]string
	}{{"To", &p.To}, {"Cc", &p.CC}, {"Reply-To", &p.ReplyTo}} {
		for _, value := range msg.Header[field.name] {
			addresses, err := headerAddressParser.ParseList(value)
			if err != nil {
				return Parsed{}, fmt.Errorf("invalid %s header", field.name)
			}
			for _, address := range addresses {
				*field.out = append(*field.out, strings.ToLower(address.Address))
			}
		}
	}
	textSeen, htmlSeen := false, false
	w := walker{maxDepth: limits.depth(), maxParts: limits.parts(), submission: true, fn: func(part partInfo, body io.Reader) error {
		switch strings.ToLower(strings.TrimSpace(part.Transfer)) {
		case "", "7bit", "8bit", "binary", "base64", "quoted-printable":
		default:
			return fmt.Errorf("unsupported transfer encoding")
		}
		content, err := io.ReadAll(decodeTransfer(part.Transfer, body))
		if err != nil {
			return err
		}
		if part.IsAttachment {
			if len(content) == 0 {
				return fmt.Errorf("empty attachment is unsupported")
			}
			p.Attachments = append(p.Attachments, Attachment{
				Filename: safeFilename(part.Filename, len(p.Attachments)+1, part.Media), ContentType: part.Media, Content: content,
			})
			return nil
		}
		switch strings.ToLower(strings.TrimSpace(part.Params["charset"])) {
		case "", "utf-8", "us-ascii", "iso-8859-1", "latin1", "latin-1", "windows-1252", "cp1252":
		default:
			return fmt.Errorf("unsupported character set")
		}
		content = convertCharset(content, part.Params["charset"])
		if !utf8.Valid(content) {
			return fmt.Errorf("invalid text encoding")
		}
		switch {
		case part.Media == "text/plain" && !textSeen:
			p.Text, textSeen = string(content), true
		case part.Media == "text/html" && !htmlSeen:
			p.HTML, htmlSeen = string(content), true
		default:
			return fmt.Errorf("unsupported or repeated MIME body part")
		}
		return nil
	}}
	if err := w.walk(textproto.MIMEHeader(msg.Header), msg.Body); err != nil {
		return Parsed{}, err
	}
	return p, nil
}
