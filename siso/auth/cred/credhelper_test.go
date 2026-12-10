// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package cred

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestCredHelperRefreshEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var calls int
		h := &credHelper{
			path: "test-helper",
			runFunc: func(ctx context.Context, endpoint string) (credHelperResp, error) {
				calls++
				exp := time.Now().Add(1 * time.Hour)
				return credHelperResp{
					Headers: map[string][]string{
						"Authorization": {fmt.Sprintf("Bearer tok-%d", calls)},
					},
					Expires: exp.Format(time.RFC3339),
				}, nil
			},
		}

		// Initial fetch.
		exp1 := time.Now().Add(1 * time.Hour)
		tok, err := h.token(ctx)
		if err != nil {
			t.Fatalf("token() error = %v", err)
		}
		if tok.AccessToken != "tok-1" {
			t.Errorf("AccessToken = %q, want %q", tok.AccessToken, "tok-1")
		}
		// Token.Expiry should preserve the true expiry, not refreshAt.
		if !tok.Expiry.Equal(exp1) {
			t.Errorf("Expiry = %v, want %v", tok.Expiry, exp1)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1", calls)
		}

		// Just before refreshAt (expires - earlyExpiry): still cached.
		time.Sleep(1*time.Hour - earlyExpiry - time.Second)
		tok, err = h.token(ctx)
		if err != nil {
			t.Fatalf("token() error = %v", err)
		}
		if tok.AccessToken != "tok-1" || calls != 1 {
			t.Errorf("before refreshAt: token=%q calls=%d, want tok-1, 1", tok.AccessToken, calls)
		}

		// Past refreshAt: refreshes early.
		time.Sleep(2 * time.Second)
		exp2 := time.Now().Add(1 * time.Hour)
		tok, err = h.token(ctx)
		if err != nil {
			t.Fatalf("token() error = %v", err)
		}
		if tok.AccessToken != "tok-2" || calls != 2 {
			t.Errorf("after refreshAt: token=%q calls=%d, want tok-2, 2", tok.AccessToken, calls)
		}
		if !tok.Expiry.Equal(exp2) {
			t.Errorf("Expiry = %v, want %v", tok.Expiry, exp2)
		}
	})
}

func TestCredHelperCachedNoHotLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var calls int
		cachedTok := ""
		var cachedExp time.Time

		// Simulates a helper like googleCredHelper that caches on disk until expires.
		h := &credHelper{
			path: "caching-helper",
			runFunc: func(ctx context.Context, endpoint string) (credHelperResp, error) {
				calls++
				if cachedTok == "" || !time.Now().Before(cachedExp) {
					cachedTok = fmt.Sprintf("tok-%d", calls)
					cachedExp = time.Now().Add(55 * time.Minute)
				}
				return credHelperResp{
					Headers: map[string][]string{
						"Authorization": {"Bearer " + cachedTok},
					},
					Expires: cachedExp.Format(time.RFC3339),
				}, nil
			},
		}

		// Initial fetch at t=0, expires at 55m.
		tok, err := h.token(ctx)
		if err != nil {
			t.Fatalf("token() error = %v", err)
		}
		if tok.AccessToken != "tok-1" || calls != 1 {
			t.Fatalf("initial: token=%q calls=%d, want tok-1, 1", tok.AccessToken, calls)
		}

		// Cross refreshAt (55m - earlyExpiry): helper runs once and returns the
		// cached token with <= earlyExpiry remaining.
		time.Sleep(55*time.Minute - earlyExpiry + time.Second)
		tok, err = h.token(ctx)
		if err != nil {
			t.Fatalf("token() error = %v", err)
		}
		if tok.AccessToken != "tok-1" || calls != 2 {
			t.Fatalf("at refreshAt: token=%q calls=%d, want tok-1, 2", tok.AccessToken, calls)
		}

		// Subsequent calls before expires must NOT hot-loop the helper.
		for range 5 {
			time.Sleep(30 * time.Second)
			tok, err = h.token(ctx)
			if err != nil {
				t.Fatalf("token() error = %v", err)
			}
			if tok.AccessToken != "tok-1" || calls != 2 {
				t.Fatalf("between refreshAt and expires: token=%q calls=%d, want tok-1, 2", tok.AccessToken, calls)
			}
		}

		// Once past expires (55m), helper cache has expired and mints a new token.
		time.Sleep(earlyExpiry)
		tok, err = h.token(ctx)
		if err != nil {
			t.Fatalf("token() error = %v", err)
		}
		if tok.AccessToken != "tok-3" || calls != 3 {
			t.Fatalf("after expires: token=%q calls=%d, want tok-3, 3", tok.AccessToken, calls)
		}
	})
}
