package mail

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"net/url"
	"strings"
	"time"
)

// compose writes m in UTF-8 with CRLF line ends, and returns the bare
// address it goes to. Text only is one text/plain part. With HTML it is
// multipart/alternative, the text first, and with inline images that sits
// in a multipart/related beside them. With files, all of that is the first
// part of a multipart/mixed and each file a part after it.
func compose(from mail.Address, m Message, at time.Time) (msg []byte, rcpt string, err error) {
	to, err := mail.ParseAddress(m.To)
	if err != nil {
		return nil, "", fmt.Errorf("mail: recipient: %w", err)
	}
	if !addrSpec(to.Address) {
		return nil, "", fmt.Errorf("mail: recipient: %q has a character that SMTP would need quoted", to.Address)
	}
	id := m.ID
	if id == "" {
		id = rand.Text()
	}
	headers := [][2]string{
		{"From", from.String()},
		{"To", to.String()},
		{"Subject", encodeWords(m.Subject)},
		{"Date", at.Format(time.RFC1123Z)},
		{"Message-ID", "<" + id + "@" + from.Address[strings.LastIndexByte(from.Address, '@')+1:] + ">"},
		{"Auto-Submitted", "auto-generated"},
	}
	if m.ReplyTo != "" {
		r, err := mail.ParseAddress(m.ReplyTo)
		if err != nil {
			return nil, "", fmt.Errorf("mail: reply-to: %w", err)
		}
		headers = append(headers, [2]string{"Reply-To", r.String()})
	}
	if m.Unsubscribe != "" {
		if u, err := url.Parse(m.Unsubscribe); err != nil || u.Scheme != "https" || u.Host == "" || !visible(m.Unsubscribe) || strings.ContainsAny(m.Unsubscribe, "<>,") {
			return nil, "", errors.New("mail: Unsubscribe is no https URL in ASCII")
		}
		headers = append(headers, [2]string{"List-Unsubscribe", "<" + m.Unsubscribe + ">"})
		if m.UnsubscribePost {
			headers = append(headers, [2]string{"List-Unsubscribe-Post", "List-Unsubscribe=One-Click"})
		}
	}
	headers = append(headers, [2]string{"MIME-Version", "1.0"})

	if !visible(id) || strings.ContainsAny(id, "<>@") || strings.ContainsAny(m.Subject+m.To+m.ReplyTo, "\r\n") {
		return nil, "", errors.New("mail: a character that a header cannot hold")
	}
	for _, i := range m.Inlines {
		if _, _, err := mime.ParseMediaType(i.Type); err != nil || !visible(i.CID) || !visible(i.Type) || strings.ContainsAny(i.CID, "<>") || len(i.Data) == 0 {
			return nil, "", fmt.Errorf("mail: inline image %q has a bad CID or type, or no data", i.CID)
		}
	}
	for _, f := range m.Files {
		if _, _, err := mime.ParseMediaType(f.Type); err != nil || strings.ContainsAny(f.Name+f.Type, "\r\n") || f.Name == "" || len(f.Data) == 0 {
			return nil, "", fmt.Errorf("mail: attachment %q has a bad name or type, or no data", f.Name)
		}
	}

	var b bytes.Buffer
	for _, h := range headers {
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	if len(m.Files) == 0 {
		writeContent(&b, m)
		return checked(b.Bytes(), to.Address)
	}
	mixed := open(&b, "mixed", "")
	b.WriteString("--" + mixed + "\r\n")
	writeContent(&b, m)
	for _, f := range m.Files {
		b.WriteString("--" + mixed + "\r\n")
		writeData(&b, f.Type, mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}), "", f.Data)
	}
	b.WriteString("--" + mixed + "--\r\n")
	return checked(b.Bytes(), to.Address)
}

// checked refuses a line longer than SMTP takes. Bodies are encoded, so only
// a subject or a name can make one.
func checked(msg []byte, rcpt string) ([]byte, string, error) {
	for l := range bytes.SplitSeq(msg, []byte("\r\n")) {
		if len(l) > 998 {
			return nil, "", fmt.Errorf("mail: a header line of %d bytes, more than 998: %.40q", len(l), l)
		}
	}
	return msg, rcpt, nil
}

// addrSpec reports whether a may stand between the angle brackets of MAIL
// and RCPT as it is. An address that needs quoting may not: ParseAddress has
// taken its quotes off.
func addrSpec(a string) bool {
	at := strings.LastIndexByte(a, '@')
	return at > 0 && at < len(a)-1 && !strings.ContainsFunc(a, func(r rune) bool {
		return r <= ' ' || r == 0x7f || strings.ContainsRune("<>\"\\,;:()", r)
	})
}

// visible reports whether s is not empty and all printable ASCII without
// spaces.
func visible(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r >= 0x7f })
}

// encodeWords encodes a subject that is not ASCII, one encoded word a line.
func encodeWords(s string) string {
	e := mime.QEncoding.Encode("utf-8", s)
	if e == s {
		return s
	}
	return strings.ReplaceAll(e, "?= =?", "?=\r\n =?")
}

// open writes a multipart's Content-Type and returns its boundary.
func open(b *bytes.Buffer, kind, params string) string {
	boundary := kind + "-" + rand.Text()
	b.WriteString("Content-Type: multipart/" + kind + ";" + params + "\r\n boundary=\"" + boundary + "\"\r\n\r\n")
	return boundary
}

// writeContent writes the body without the files, its Content-Type first.
func writeContent(b *bytes.Buffer, m Message) {
	switch {
	case m.HTML == "":
		writeText(b, "text/plain", m.Text)
	case len(m.Inlines) == 0:
		writeAlternative(b, m)
	default:
		rel := open(b, "related", " type=\"multipart/alternative\";")
		b.WriteString("--" + rel + "\r\n")
		writeAlternative(b, m)
		for _, i := range m.Inlines {
			b.WriteString("--" + rel + "\r\n")
			writeData(b, i.Type, "inline", i.CID, i.Data)
		}
		b.WriteString("--" + rel + "--\r\n")
	}
}

// writeAlternative writes the text and the HTML, the HTML last: the last
// part is the one a client prefers.
func writeAlternative(b *bytes.Buffer, m Message) {
	alt := open(b, "alternative", "")
	b.WriteString("--" + alt + "\r\n")
	writeText(b, "text/plain", m.Text)
	b.WriteString("--" + alt + "\r\n")
	writeText(b, "text/html", m.HTML)
	b.WriteString("--" + alt + "--\r\n")
}

func writeText(b *bytes.Buffer, typ, body string) {
	b.WriteString("Content-Type: " + typ + "; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	qp := quotedprintable.NewWriter(b) // a Buffer never fails
	qp.Write([]byte(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")))
	qp.Close()
	b.WriteString("\r\n")
}

func writeData(b *bytes.Buffer, typ, disposition, cid string, data []byte) {
	b.WriteString("Content-Type: " + typ + "\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: " + disposition + "\r\n")
	if cid != "" {
		b.WriteString("Content-ID: <" + cid + ">\r\n")
	}
	b.WriteString("\r\n")
	enc := base64.StdEncoding.EncodeToString(data)
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
}
