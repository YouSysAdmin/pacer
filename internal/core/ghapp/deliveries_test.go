// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package ghapp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHookDeliveries_DecodesAndPages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/hook/deliveries" || r.URL.Query().Get("per_page") != "100" {
			t.Errorf("unexpected request %s", r.URL)
		}

		// Three dot-separated parts: the App JWT, not an installation token.
		if strings.Count(r.Header.Get("Authorization"), ".") != 2 {
			t.Errorf("want app jwt, got %q", r.Header.Get("Authorization"))
		}

		if r.URL.Query().Get("cursor") == "" {
			w.Header().Set("Link", `<https://api.github.com/app/hook/deliveries?per_page=100&cursor=v1_2%3D>; rel="next"`)
		} else if got := r.URL.Query().Get("cursor"); got != "v1_2=" {
			t.Errorf("cursor: %q", got)
		}

		_, _ = w.Write([]byte(`[{"id":9007199254740993,"guid":"g-1","delivered_at":"2026-12-31T13:00:00Z","status":"Invalid HTTP Response: 503","status_code":503,"event":"workflow_job","action":"queued"}]`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)

	list, next, err := c.HookDeliveries(t.Context(), "")
	if err != nil {
		t.Fatalf("HookDeliveries: %v", err)
	}

	if len(list) != 1 || list[0].ID != 9007199254740993 || list[0].GUID != "g-1" ||
		list[0].StatusCode != 503 || list[0].DeliveredAt.IsZero() {
		t.Fatalf("decoded: %+v", list)
	}

	if next != "v1_2=" {
		t.Fatalf("next: %q", next)
	}

	if _, next, err = c.HookDeliveries(t.Context(), next); err != nil || next != "" {
		t.Fatalf("last page: next=%q err=%v", next, err)
	}
}

func TestRedeliverHook(t *testing.T) {
	status := http.StatusAccepted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/hook/deliveries/7/attempts" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}

		w.WriteHeader(status)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)

	if err := c.RedeliverHook(t.Context(), 7); err != nil {
		t.Fatalf("RedeliverHook: %v", err)
	}

	status = http.StatusNotFound
	err := c.RedeliverHook(t.Context(), 7)
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404 APIError, got %v", err)
	}
}
