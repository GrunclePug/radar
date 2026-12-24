package discord

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMentions(t *testing.T) {
	b, err := json.Marshal(Message{Embeds: []Embed{{Description: "@everyone <@1>"}}})
	if err != nil || !strings.Contains(string(b), `"allowed_mentions":{"parse":[]}`) || strings.Contains(string(b), "content") {
		t.Errorf("without a mention: %s, %v", b, err)
	}
	b, _ = json.Marshal(Message{Mention: "42", Silent: true})
	if s := string(b); !strings.Contains(s, `"parse":[],"users":["42"]`) || !strings.Contains(s, `"flags":4096`) || !strings.Contains(s, `\u003c@42\u003e`) {
		t.Errorf("with a mention: %s", s)
	}
}

func TestPost(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("wait") != "true" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request %s %v", r.URL, r.Header)
		}
		if calls == 1 {
			w.Header().Set("Retry-After", "0.01")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		io.WriteString(w, `{"id":"99"}`)
	}))
	defer srv.Close()
	id, err := New(srv.URL+"?thread_id=1", "test").Post(context.Background(), Message{})
	if err != nil || id != "99" || calls != 2 {
		t.Errorf("id %q after %d calls, %v", id, calls, err)
	}
}

func TestErrorsHideTheURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "can't serve "+r.URL.String(), http.StatusBadRequest)
	}))
	_, err := New(srv.URL+"/hunter2", "test").Post(context.Background(), Message{})
	if se, ok := errors.AsType[*StatusError](err); !ok || se.Code != 400 || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("status: %v", err)
	}
	srv.Close()
	for _, url := range []string{srv.URL + "/hunter2", "https://exa mple/hunter2"} {
		if _, err := New(url, "test").Post(context.Background(), Message{}); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%v", err)
		}
	}
}

func TestEscapeAndTime(t *testing.T) {
	if got := Escape("**[x](https://e.com)** <@1> @here"); strings.Contains(got, "**") || strings.Contains(got, "[x](") || strings.Contains(got, "<@1") {
		t.Errorf("escaped: %s", got)
	}
	if got := Time(time.Unix(5, 0)); got != "<t:5:f> (<t:5:R>)" {
		t.Errorf("time: %s", got)
	}
}
