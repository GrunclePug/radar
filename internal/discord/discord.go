// Package discord posts messages through a channel's webhook.
package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Discord's limits.
const (
	MaxEmbeds      = 10
	MaxTitle       = 256
	MaxDescription = 4096
	MaxField       = 1024
	MaxTotal       = 6000 // over all embeds of a message
)

const silent = 1 << 12 // SUPPRESS_NOTIFICATIONS

type Field struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline,omitempty"`
}

type Footer struct {
	Text string `json:"text"`
}

type Embed struct {
	Title       string  `json:"title,omitempty"`
	URL         string  `json:"url,omitempty"`
	Description string  `json:"description,omitempty"`
	Color       int     `json:"color,omitempty"`
	Fields      []Field `json:"fields,omitempty"`
	Footer      *Footer `json:"footer,omitempty"`
}

// Size counts the characters Discord counts toward MaxTotal.
func (e Embed) Size() int {
	n := utf8.RuneCountInString(e.Title) + utf8.RuneCountInString(e.Description)
	for _, f := range e.Fields {
		n += utf8.RuneCountInString(f.Name) + utf8.RuneCountInString(f.Value)
	}
	if e.Footer != nil {
		n += utf8.RuneCountInString(e.Footer.Text)
	}
	return n
}

// Message is one post. Mention is the only user it can notify; without it the
// post notifies nobody, whatever its text says.
type Message struct {
	Mention string
	Silent  bool
	Embeds  []Embed
}

func (m Message) MarshalJSON() ([]byte, error) {
	type mentions struct {
		Parse []string `json:"parse"`
		Users []string `json:"users,omitempty"`
	}
	out := struct {
		Content  string   `json:"content,omitempty"`
		Embeds   []Embed  `json:"embeds"`
		Mentions mentions `json:"allowed_mentions"`
		Flags    int      `json:"flags,omitempty"`
	}{Embeds: m.Embeds, Mentions: mentions{Parse: []string{}}}
	if m.Mention != "" {
		out.Content = "<@" + m.Mention + ">"
		out.Mentions.Users = []string{m.Mention}
	}
	if m.Silent {
		out.Flags = silent
	}
	return json.Marshal(out)
}

// StatusError is an answer other than success.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("discord: HTTP %d %s", e.Code, e.Message))
}

// Webhook posts to one channel. Its URL is a secret and never appears in an
// error.
type Webhook struct {
	URL       string
	UserAgent string
	HTTP      *http.Client
}

func New(webhook, version string) *Webhook {
	return &Webhook{URL: webhook, UserAgent: "radar/" + version, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// Post sends m and returns the ID of the message.
func (w *Webhook) Post(ctx context.Context, m Message) (string, error) {
	body, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	for try := 0; ; try++ {
		id, wait, err := w.post(ctx, body)
		if err == nil || wait <= 0 || wait > 20*time.Second || try == 2 {
			return id, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (w *Webhook) post(ctx context.Context, body []byte) (id string, wait time.Duration, err error) {
	u, err := url.Parse(w.URL)
	if err != nil {
		return "", 0, errors.New("discord: the webhook URL is not valid")
	}
	q := u.Query()
	q.Set("wait", "true") // without it Discord doesn't confirm the post
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return "", 0, errors.New("discord: the webhook URL is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", w.UserAgent)
	resp, err := w.HTTP.Do(req)
	if err != nil {
		// url.Error prints the URL.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return "", 0, fmt.Errorf("discord: %w", err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, fmt.Errorf("discord: read answer: %w", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		if s, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil {
			wait = time.Duration(s*float64(time.Second)) + 100*time.Millisecond
		}
	}
	if resp.StatusCode/100 != 2 {
		// Only Discord's own message: a proxy's error page may repeat the URL.
		var problem struct {
			Message string `json:"message"`
		}
		json.Unmarshal(answer, &problem)
		return "", wait, &StatusError{Code: resp.StatusCode, Message: problem.Message}
	}
	var msg struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(answer, &msg); err != nil || msg.ID == "" {
		return "", 0, errors.New("discord: the answer has no message ID")
	}
	return msg.ID, 0, nil
}

var special = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "~", `\~`, "`", "\\`", "|", `\|`,
	"<", `\<`, ">", `\>`, "[", `\[`, "]", `\]`, "#", `\#`, "@", "@\u200b")

// Title makes text from elsewhere safe where Markdown may not be rendered.
func Title(s string) string { return plain.Replace(s) }

var plain = strings.NewReplacer("[", "(", "]", ")", "<", "‹", ">", "›", "@", "@\u200b")

// Escape makes text from elsewhere show as written, without formatting,
// masked links or mentions.
func Escape(s string) string { return special.Replace(s) }

// Time shows t in the reader's own time zone, with how far off it is.
func Time(t time.Time) string { return fmt.Sprintf("<t:%d:f> (<t:%d:R>)", t.Unix(), t.Unix()) }

// Relative shows only how far off t is.
func Relative(t time.Time) string { return fmt.Sprintf("<t:%d:R>", t.Unix()) }
