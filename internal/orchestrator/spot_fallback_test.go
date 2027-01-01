// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package orchestrator

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"

	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/models/audit"
	"github.com/yousysadmin/pacer/internal/models/job"
	"github.com/yousysadmin/pacer/internal/models/pool"
	projectmodel "github.com/yousysadmin/pacer/internal/models/project"
	"github.com/yousysadmin/pacer/internal/testutil/runtimeutil"
)

// fakeEC2 answers launches over HTTP, so tests see the real request.
// spotErr and odErr are the error codes per market, empty launches.
type fakeEC2 struct {
	spotErr, odErr string
	refused        string // error code of the whole request
	launches       []url.Values
}

func (f *fakeEC2) markets() []string {
	var out []string
	for _, v := range f.launches {
		out = append(out, marketOf(v))
	}

	return out
}

func marketOf(v url.Values) string {
	if v.Get("TargetCapacitySpecification.DefaultTargetCapacityType") == "spot" ||
		v.Get("InstanceMarketOptions.MarketType") == "spot" {
		return "spot"
	}

	return "on-demand"
}

func (f *fakeEC2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	v, _ := url.ParseQuery(string(body))
	action := v.Get("Action")
	if action != "CreateFleet" && action != "RunInstances" {
		_, _ = fmt.Fprintf(w, "<%sResponse><return>true</return></%sResponse>", action, action)

		return
	}

	f.launches = append(f.launches, v)
	code := f.odErr
	if marketOf(v) == "spot" {
		code = f.spotErr
	}

	if f.refused != "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, "<Response><Errors><Error><Code>%s</Code><Message>no</Message></Error></Errors></Response>", f.refused)

		return
	}

	switch {
	case action == "CreateFleet" && code != "":
		_, _ = fmt.Fprintf(w, "<CreateFleetResponse><errorSet><item><errorCode>%s</errorCode></item></errorSet></CreateFleetResponse>", code)
	case action == "CreateFleet":
		_, _ = io.WriteString(w, "<CreateFleetResponse><fleetInstanceSet><item><instanceIds><item>i-1</item></instanceIds><instanceType>t3.small</instanceType></item></fleetInstanceSet></CreateFleetResponse>")
	case code != "":
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, "<Response><Errors><Error><Code>%s</Code><Message>no</Message></Error></Errors></Response>", code)
	default:
		_, _ = io.WriteString(w, "<RunInstancesResponse><instancesSet><item><instanceId>i-1</instanceId></item></instancesSet></RunInstancesResponse>")
	}
}

// spawnOnce runs one spawn of a job that already failed attempts times.
func spawnOnce(t *testing.T, fake *fakeEC2, method string, fallback bool, attempts int) (*env.Runtime, error, bool) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	rt := runtimeutil.NewRuntime(t, &env.Config{})
	rt.EC2 = ec2.New(ec2.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
	})
	if err := rt.Store.Project.Put(t.Context(), &projectmodel.Project{ID: "p", Name: "p", Scope: projectmodel.ScopeRepo, Tags: map[string]string{}}); err != nil {
		t.Fatal(err)
	}

	p := &pool.Pool{ID: "po", ProjectID: "p", Name: "default", IsDefault: true, AMIID: "ami-1",
		InstanceTypes: []string{"t3.small"}, SubnetIDs: []string{"s-1"}, MaxRuntimeMinutes: 60, MaxConcurrentRunners: 5,
		Spot: true, SpotFallback: fallback, SpawnMethod: method, LaunchTemplateID: "lt-1"}
	if err := rt.Store.Pool.Put(t.Context(), p); err != nil {
		t.Fatal(err)
	}

	if err := rt.Store.Job.Put(t.Context(), &job.Job{ID: "j", GHJobID: 1, GHRunID: 1, InstallationID: 1,
		RepoFullName: "o/r", ProjectID: p.ProjectID, PoolID: p.ID, Status: job.StatusQueued, Attempts: attempts,
		Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}

	bindRepo(t, rt, "o/r", "p")

	j, err := rt.Store.Job.Claim(t.Context(), time.Now().UTC())
	if err != nil || j == nil {
		t.Fatalf("claim: %v %v", j, err)
	}

	o := &Orchestrator{Runtime: rt, HMACKey: []byte("k")}
	spawnErr, exhausted := o.spawn(t.Context(), j)

	return rt, spawnErr, exhausted
}

func TestSpotFallback(t *testing.T) {
	const dry = "InsufficientInstanceCapacity"
	for _, tc := range []struct {
		name      string
		fake      fakeEC2
		fallback  bool
		attempts  int
		markets   []string
		exhausted bool
	}{
		{"spot available", fakeEC2{}, true, 5, []string{"spot"}, false},
		{"off by default", fakeEC2{spotErr: dry}, false, 5, []string{"spot"}, true},
		{"too early", fakeEC2{spotErr: dry}, true, 1, []string{"spot"}, true},
		{"falls back", fakeEC2{spotErr: dry}, true, 2, []string{"spot", "on-demand"}, false},
		{"spot quota", fakeEC2{spotErr: "MaxSpotInstanceCountExceeded"}, true, 2, []string{"spot", "on-demand"}, false},
		{"both dry", fakeEC2{spotErr: dry, odErr: dry}, true, 2, []string{"spot", "on-demand"}, true},
		{"on-demand refused keeps retrying", fakeEC2{spotErr: dry, odErr: "VcpuLimitExceeded"}, true, 2, []string{"spot", "on-demand"}, true},
	} {
		for _, method := range []string{SpawnMethodFleet, SpawnMethodRunInstances} {
			// Without a fallback the LT names the market, so the request
			// itself does not show it for RunInstances.
			if method == SpawnMethodRunInstances && !tc.fallback {
				continue
			}

			t.Run(tc.name+"/"+method, func(t *testing.T) {
				fake := tc.fake
				rt, err, exhausted := spawnOnce(t, &fake, method, tc.fallback, tc.attempts)
				if !slices.Equal(fake.markets(), tc.markets) || exhausted != tc.exhausted || (err != nil) != tc.exhausted {
					t.Fatalf("markets=%v exhausted=%v err=%v", fake.markets(), exhausted, err)
				}

				if tc.exhausted {
					return
				}

				wantSpot := len(tc.markets) == 1
				i := mustGetInstance(t, rt, "i-1")
				if i.Spot != wantSpot {
					t.Fatalf("instance recorded as spot=%v", i.Spot)
				}

				entries, _ := rt.Store.Audit.List(t.Context(), audit.ListFilter{Action: audit.ActionInstanceLaunched})
				if len(entries) != 1 || !strings.Contains(entries[0].Detail, fmt.Sprintf(`"spot_fallback":%v`, !wantSpot)) {
					t.Fatalf("audit: %+v", entries)
				}
			})
		}
	}
}

// AWS would answer a reused token with the failed spot request.
func TestSpotFallback_UsesItsOwnClientToken(t *testing.T) {
	fake := &fakeEC2{spotErr: "InsufficientInstanceCapacity"}
	if _, err, _ := spawnOnce(t, fake, SpawnMethodFleet, true, 2); err != nil {
		t.Fatal(err)
	}

	a, b := fake.launches[0].Get("ClientToken"), fake.launches[1].Get("ClientToken")
	if a == "" || a == b {
		t.Fatalf("tokens: %q %q", a, b)
	}
}

func TestSpawn_RefusedRequest(t *testing.T) {
	for code, retry := range map[string]bool{
		"RequestLimitExceeded":  true,
		"VcpuLimitExceeded":     true,
		"UnauthorizedOperation": false,
	} {
		for _, method := range []string{SpawnMethodFleet, SpawnMethodRunInstances} {
			fake := &fakeEC2{refused: code}
			_, err, exhausted := spawnOnce(t, fake, method, false, 0)
			if err == nil || exhausted != retry {
				t.Errorf("%s/%s: err=%v exhausted=%v", code, method, err, exhausted)
			}
		}
	}
}

func TestSpotFallback_ThrottlingIsNotAShortage(t *testing.T) {
	for _, method := range []string{SpawnMethodFleet, SpawnMethodRunInstances} {
		fake := &fakeEC2{spotErr: throttledCode}
		_, err, exhausted := spawnOnce(t, fake, method, true, 5)
		if err == nil || !exhausted || slices.Contains(fake.markets(), "on-demand") {
			t.Errorf("%s: err=%v exhausted=%v markets=%v", method, err, exhausted, fake.markets())
		}
	}
}
