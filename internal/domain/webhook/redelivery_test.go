// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yousysadmin/pacer/internal/core/ghapp"
	jobmodel "github.com/yousysadmin/pacer/internal/models/job"
)

type fakeJobs struct {
	body  string
	err   error
	calls int
}

func (f *fakeJobs) WorkflowJob(context.Context, int64, string, string, int64) ([]byte, error) {
	f.calls++

	return []byte(f.body), f.err
}

func queuedCreatedAt(t *testing.T, ghJobID int64, created time.Time) []byte {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(workflowJobQueued("octocat/hello-world", ghJobID, []string{"self-hosted", "demo"}), &p); err != nil {
		t.Fatalf("decode: %v", err)
	}

	p["workflow_job"].(map[string]any)["created_at"] = created.UTC().Format(time.RFC3339)
	b, _ := json.Marshal(p)

	return b
}

// A delivery that failed with a 500 has to work when it comes back
// under the same id.
func TestWebhook_FailedDeliveryCanBeRedelivered(t *testing.T) {
	h := newHarness(t)
	seedRepoBoundProject(t, h.rt, "p-1", "demo", "octocat/hello-world", "po-1", "default", true, nil)
	body := workflowJobQueued("octocat/hello-world", 1, []string{"self-hosted", "demo"})
	hdr := map[string]string{"X-GitHub-Event": "workflow_job", "X-GitHub-Delivery": "del-1"}

	exec := func(q string) {
		t.Helper()
		if _, err := h.rt.DB.DB().ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`ALTER TABLE jobs RENAME TO jobs_gone`)
	if resp := h.post(t, body, hdr); resp.StatusCode != 500 {
		t.Fatalf("broken store: want 500, got %d", resp.StatusCode)
	}

	exec(`ALTER TABLE jobs_gone RENAME TO jobs`)

	resp := h.post(t, body, hdr)
	if got := bodyOf(t, resp); resp.StatusCode != 200 || !strings.Contains(got, "enqueued") {
		t.Fatalf("redelivery: %d %s", resp.StatusCode, got)
	}

	if got := bodyOf(t, h.post(t, body, hdr)); !strings.Contains(got, "duplicate") {
		t.Fatalf("handled delivery must still dedup, got %s", got)
	}
}

func TestWebhook_LateQueuedEventIsCheckedWithGitHub(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name     string
		created  time.Time
		gh       fakeJobs
		enqueued bool
		calls    int
	}{
		{"fresh is not checked", time.Now(), fakeJobs{body: `{"status":"completed"}`}, true, 0},
		{"still queued", old, fakeJobs{body: `{"status":"queued"}`}, true, 1},
		{"completed", old, fakeJobs{body: `{"status":"completed"}`}, false, 1},
		{"in progress", old, fakeJobs{body: `{"status":"in_progress"}`}, false, 1},
		{"deleted", old, fakeJobs{err: &ghapp.APIError{StatusCode: 404}}, false, 1},
		{"github down", old, fakeJobs{err: errors.New("timeout")}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.handler.GH = &tc.gh
			seedRepoBoundProject(t, h.rt, "p-1", "demo", "octocat/hello-world", "po-1", "default", true, nil)
			resp := h.post(t, queuedCreatedAt(t, 5, tc.created),
				map[string]string{"X-GitHub-Event": "workflow_job", "X-GitHub-Delivery": "d"})
			if resp.StatusCode != 200 {
				t.Fatalf("status %d", resp.StatusCode)
			}

			n, err := h.rt.Store.Job.Count(t.Context(), jobmodel.ListFilter{})
			if err != nil {
				t.Fatalf("Count: %v", err)
			}

			if (n == 1) != tc.enqueued || tc.gh.calls != tc.calls {
				t.Fatalf("jobs=%d calls=%d, want enqueued=%v calls=%d", n, tc.gh.calls, tc.enqueued, tc.calls)
			}
		})
	}
}
