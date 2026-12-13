package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Telegram sends messages with sendMessage only (never getUpdates).
type Telegram struct {
	api    string
	token  string
	chats  []int64
	client *http.Client
	queue  chan string
	sleep  func(time.Duration)
}

// NewTelegram builds a sender with a buffered queue of 64 messages.
func NewTelegram(api, token string, chats []int64) *Telegram {
	return &Telegram{
		api:    strings.TrimRight(api, "/"),
		token:  token,
		chats:  chats,
		client: &http.Client{Timeout: 10 * time.Second},
		queue:  make(chan string, 64),
		sleep:  time.Sleep,
	}
}

// Enqueue never blocks; the message is dropped (and logged) if the queue is full.
func (t *Telegram) Enqueue(text string) {
	select {
	case t.queue <- text:
	default:
		log.Printf("telegram queue full, dropping message")
	}
}

// Run is the single sender goroutine; it exits when ctx is done.
func (t *Telegram) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case text := <-t.queue:
			t.sendAll(text)
		}
	}
}

func (t *Telegram) redact(s string) string {
	if t.token == "" {
		return s
	}
	return strings.ReplaceAll(s, t.token, "***")
}

func (t *Telegram) sendAll(text string) {
	for _, chat := range t.chats {
		if err := t.sendOne(chat, text); err != nil {
			log.Printf("telegram send to %d failed: %s", chat, t.redact(err.Error()))
		} else {
			log.Printf("telegram send to %d ok", chat)
		}
	}
}

func (t *Telegram) sendOne(chat int64, text string) error {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		wait, err := t.attempt(chat, text)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == 3 {
			break
		}
		if wait <= 0 {
			wait = time.Second
		}
		t.sleep(wait)
	}
	return lastErr
}

// attempt performs one HTTP call; wait is a suggested delay before the next try.
func (t *Telegram) attempt(chat int64, text string) (time.Duration, error) {
	form := url.Values{}
	form.Set("chat_id", strconv.FormatInt(chat, 10))
	form.Set("text", text)
	form.Set("disable_web_page_preview", "true")
	resp, err := t.client.PostForm(t.api+"/bot"+t.token+"/sendMessage", form)
	if err != nil {
		return 0, errors.New(t.redact(err.Error()))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusOK {
		return 0, nil
	}
	var wait time.Duration
	if resp.StatusCode == http.StatusTooManyRequests {
		var r struct {
			Parameters struct {
				RetryAfter int `json:"retry_after"`
			} `json:"parameters"`
		}
		if json.Unmarshal(body, &r) == nil && r.Parameters.RetryAfter > 0 {
			wait = time.Duration(r.Parameters.RetryAfter) * time.Second
			if wait > 60*time.Second {
				wait = 60 * time.Second
			}
		}
	}
	return wait, fmt.Errorf("telegram HTTP %d", resp.StatusCode)
}
