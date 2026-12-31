// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package server

import (
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/filesystem"
	"github.com/gofiber/fiber/v2/middleware/limiter"

	"github.com/yousysadmin/pacer"
	"github.com/yousysadmin/pacer/internal/core/env"
	"github.com/yousysadmin/pacer/internal/domain/audit"
	"github.com/yousysadmin/pacer/internal/domain/auth"
	"github.com/yousysadmin/pacer/internal/domain/backup"
	jobdomain "github.com/yousysadmin/pacer/internal/domain/job"
	pooldomain "github.com/yousysadmin/pacer/internal/domain/pool"
	"github.com/yousysadmin/pacer/internal/domain/project"
	"github.com/yousysadmin/pacer/internal/domain/repo"
	"github.com/yousysadmin/pacer/internal/domain/runner"
	"github.com/yousysadmin/pacer/internal/domain/settings"
	"github.com/yousysadmin/pacer/internal/domain/stats"
	"github.com/yousysadmin/pacer/internal/domain/systemhealth"
	"github.com/yousysadmin/pacer/internal/domain/webhook"
)

func registerRoutes(app *fiber.App, rt *env.Runtime) {
	app.Get("/healthz", func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{"status": "ok"})
	})

	api := app.Group("/api", noStoreCache, rejectCrossOrigin(rt.Config.Server.PublicURL))

	// GitHub webhook ingest - HMAC-verified at the handler.
	// Skipped when github.disabled=true (UI-only dev mode). GHApp is nil and
	// the orchestrator that consumes webhook-enqueued jobs isn't
	// running, so the route would 500 anyway.
	// NOT under requireAuth: GitHub authenticates via the X-Hub-Signature HMAC,
	// not a session cookie.
	if rt.GHApp != nil {
		wh := &webhook.Handler{Runtime: rt, GH: rt.GHApp}
		api.Post("/webhook", wh.Receive)
	}

	// Auth endpoints - open (login obviously can't require an
	// existing session. Logout / me are cheap enough to not gate).
	// /auth/login carries a per-IP rate limit so a leaked URL can't
	// be hammered for slow brute-force. Bcrypt cost-12 already makes
	// it slow, this caps the absolute throughput.
	ah := &auth.Handler{Runtime: rt}
	loginLimiter := limiter.New(limiter.Config{
		Max:          10,
		Expiration:   time.Minute,
		KeyGenerator: clientKey,
	})
	api.Post("/auth/login", loginLimiter, ah.Login)
	api.Post("/auth/logout", ah.Logout)
	api.Get("/auth/me", requireAuth(rt), ah.Me)
	api.Get("/auth/info", ah.Info)

	// OIDC start + callback are open by definition (the user has no
	// session yet). The callback rate-limiter prevents replay loops
	// and is cheap insurance for a public endpoint.
	if rt.OIDC != nil {
		callbackLimiter := limiter.New(limiter.Config{
			Max:          30,
			Expiration:   time.Minute,
			KeyGenerator: clientKey,
		})
		api.Get("/auth/oidc/start", ah.OIDCStart)
		api.Get("/auth/oidc/callback", callbackLimiter, ah.OIDCCallback)
	}

	// Runner self-registration callbacks - HMAC-verified per request
	// against the callback token minted into the spawning instance's
	// user-data.
	// MUST be registered BEFORE the apiAuth Group below:
	// `api.Group("", requireAuth(rt))` registers requireAuth as
	// middleware on every /api/* route declared after that line.
	// Skipped in UI-only dev mode (Register depends on rt.GHApp to
	// mint JIT configs).
	if rt.GHApp != nil {
		rnH := &runner.Handler{
			Runtime:  rt,
			GHApp:    rt.GHApp,
			HMACKey:  []byte(rt.Config.GitHub.CallbackHMACSecret),
			Identity: rt.Identity,
		}
		// /runner/bootstrap is authenticated by the global bootstrap
		// API token (Authorization: Bearer ...) plus the AWS-signed
		// instance identity document rather than per-job
		// HMAC, since the in-instance script doesn't yet have its
		// per-job callback token at this point - that's what
		// bootstrap returns.
		api.Post("/runner/bootstrap", rnH.Bootstrap)
		api.Post("/runner/register", rnH.Register)
		api.Post("/runner/complete", rnH.Complete)
		api.Post("/runner/error", rnH.Error)
	}

	// Everything below requires an authenticated operator when
	// auth.disabled is false.
	// Sub-group so we add the middleware once instead of per-route.
	apiAuth := api.Group("", requireAuth(rt))

	// Project CRUD.
	// Project is the logical grouping. EC2 launch settings live on its pools.
	ph := &project.Handler{Runtime: rt}
	apiAuth.Post("/projects", ph.Create)
	apiAuth.Get("/projects", ph.List)
	apiAuth.Get("/projects/:id", ph.Get)
	apiAuth.Put("/projects/:id", ph.Update)
	apiAuth.Delete("/projects/:id", ph.Delete)

	// Pool CRUD.
	// Pools are nested under a project for create + list.
	// Individual pool reads / updates / deletes use a flat
	// /api/pools/:id surface.
	poolH := &pooldomain.Handler{Runtime: rt}
	apiAuth.Post("/projects/:project_id/pools", poolH.Create)
	apiAuth.Get("/projects/:project_id/pools", poolH.ListByProject)
	apiAuth.Get("/pools", poolH.List)
	apiAuth.Get("/pools/:id", poolH.Get)
	apiAuth.Put("/pools/:id", poolH.Update)
	apiAuth.Delete("/pools/:id", poolH.Delete)

	// Repo bindings.
	// full_name is "owner/name" - split into two
	// path segments so Fiber doesn't choke on the slash.
	rh := &repo.Handler{Runtime: rt}
	apiAuth.Post("/repos", rh.Bind)
	apiAuth.Get("/repos", rh.List)
	apiAuth.Get("/repos/:owner/:name", rh.Get)
	apiAuth.Delete("/repos/:owner/:name", rh.Unbind)
	apiAuth.Get("/projects/:id/repos", rh.ListByProject)

	// Jobs - read-only.
	// UI consumes /api/jobs?status=&limit= for
	// the dashboard table.
	jh := &jobdomain.Handler{Runtime: rt}
	apiAuth.Get("/jobs", jh.List)
	apiAuth.Get("/jobs/:id", jh.Get)

	// Stats - cost + activity rollup over completed jobs.
	// Read-only.
	// Best-effort estimates (launch-time price * elapsed time, no
	// EBS / data transfer).
	sh := &stats.Handler{Runtime: rt}
	apiAuth.Get("/stats", sh.Get)
	apiAuth.Get("/stats/timeseries", sh.Timeseries)
	apiAuth.Get("/stats/top-users", sh.TopUsers)
	apiAuth.Get("/stats/queue", sh.Queue)

	// Audit log - read-only, paginated, time-windowed. Append-only.
	// The prune endpoint is the only mutation path and it logs its
	// own action so the trace survives the cleanup it describes.
	auh := &audit.Handler{Runtime: rt}
	apiAuth.Get("/audit", auh.List)
	apiAuth.Post("/audit/prune", auh.Prune)

	// Config backup - export the full project/pool/repo set as a
	// single JSON document, or import one back. Import is upsert by
	// name (no UUID match across systems). Pools re-materialize their
	// LT through the same ec2lt path the pool handler uses.
	bh := &backup.Handler{Runtime: rt}
	apiAuth.Get("/backup/export", bh.Export)
	apiAuth.Post("/backup/import", bh.Import)

	// Settings - operator-managed DB-backed config. Today: just the
	// bootstrap API token (status read + rotate). Rotation also
	// re-materializes every pool's LT so the new token lands in
	// user-data without a manual pool-save click-fest.
	seH := &settings.Handler{Runtime: rt}
	apiAuth.Get("/settings/bootstrap-token", seH.GetBootstrapToken)
	apiAuth.Post("/settings/bootstrap-token/rotate", seH.RotateBootstrapToken)
	apiAuth.Get("/settings/retention", seH.GetRetention)
	apiAuth.Put("/settings/retention", seH.PutRetention)

	// System health - background-worker status surfaced for the UI
	// banner, plus a manual reconcile trigger that forces an
	// immediate reaper sweep (so an operator who just fixed an IAM
	// perm doesn't wait the full 60s for the next tick).
	shH := &systemhealth.Handler{Runtime: rt}
	apiAuth.Get("/health", shH.List)
	apiAuth.Post("/reconcile", shH.Reconcile)

	// SPA (embedded Vue build).
	// Register LAST so
	// /api/* and /healthz match before this catch-all.
	// NotFoundFile = index.html serves the single Vue shell for
	// history-mode deep links (/jobs, /settings, ...).
	sub, err := fs.Sub(pacer.Frontend, "frontend/dist")
	if err != nil {
		app.Use("/", func(c *fiber.Ctx) error {
			return c.Status(500).SendString("spa embed unavailable: " + err.Error())
		})

		return
	}

	app.Use("/", spaAllowlist(sub), spaCacheControl, filesystem.New(filesystem.Config{
		Root:         http.FS(sub),
		Index:        "index.html",
		NotFoundFile: "index.html",
	}))
}

// spaRoutePrefixes is the set of top-level paths the Vue router owns.
// Each one matches itself exactly AND any subpath (for dynamic routes
// like /jobs/123). Add an entry here when a new top-level route lands
// in frontend/src/router/index.ts - routes_test.go parses that file
// and fails when the two lists drift.
//
// Anything outside these prefixes that isn't a real embedded asset
// returns 404 instead of falling back to index.html. Without that
// gate, scanner probes (/wp-admin, /.git/config, /xmlrpc.php) get a
// 200 with the full SPA shell, which both wastes bytes and registers
// as a hit in their tooling.
var spaRoutePrefixes = []string{
	"/projects",
	"/pools",
	"/jobs",
	"/repos",
	"/stats",
	"/audit",
	"/backup",
	"/login",
	"/settings",
}

// spaAllowlist gates the embedded filesystem middleware: only requests
// for a real embedded file OR an owned SPA route reach the
// filesystem layer. Everything else is 404'd up front.
//
// The embed file set is materialized once via fs.WalkDir at startup.
// per-request lookup is O(1) map access plus a short prefix loop.
// Mounted at app.Use("/", ...), so /healthz and /api/* (registered
// earlier) are unaffected.
func spaAllowlist(sub fs.FS) fiber.Handler {
	files := make(map[string]struct{})
	_ = fs.WalkDir(sub, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}

		files["/"+path] = struct{}{}

		return nil
	})

	return func(c *fiber.Ctx) error {
		p := c.Path()
		if p == "/" {
			return c.Next()
		}

		if _, ok := files[p]; ok {
			return c.Next()
		}

		if isSPARoute(p) {
			return c.Next()
		}

		return c.SendStatus(fiber.StatusNotFound)
	}
}

// noStoreCache forces Cache-Control: no-store on every /api/* response.
// JSON returned by the API is session-bound or otherwise dynamic.
// Default browser heuristics could cache it on disk, leaking across
// users on shared machines or showing stale state after logout /
// privilege change. no-store is stricter than no-cache: it forbids
// storing entirely, in the browser AND in any intermediate proxy.
//
// Set BEFORE c.Next() so a specific handler can still override if it
// ever has reason to.
func noStoreCache(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")

	return c.Next()
}

// spaCacheControl sets Cache-Control on the embedded SPA assets after
// the filesystem middleware writes the body. It runs only on requests
// the API didn't already handle (those return earlier in the chain),
// so /api/* responses are not touched.
//
// The Vue/Vite build produces three classes of asset:
//
//   - /assets/* - content-hashed bundles (e.g. /assets/index-BSIvxOY.js,
//     hashed CSS, bundled fonts). Safe to cache forever. The filename
//     changes whenever the content changes. "immutable" additionally
//     tells the browser to skip even revalidation.
//   - the index.html shell - served for "/" AND for every SPA deep
//     link (/jobs, /settings, ...) via the NotFoundFile fallback. It
//     references the latest hashed bundle. If a stale shell is served
//     after a deploy the user would load old JS pointing at API
//     contracts that may have moved. Use no-cache so the browser
//     revalidates, getting a cheap 304 most of the time but always
//     picking up new deploys. Matching the route prefixes here matters:
//     the deep-link response IS the shell even though the path has no
//     .html suffix.
//   - everything else (public/ passthrough: logos) - stable filenames,
//     no hash. A 1-day public cache balances bandwidth against the
//     rare logo replacement. The embedded ETag/Last-Modified will
//     catch updates on revalidation.
func spaCacheControl(c *fiber.Ctx) error {
	if err := c.Next(); err != nil {
		return err
	}

	path := c.Path()
	switch {
	case strings.HasPrefix(path, "/assets/"):
		c.Set(fiber.HeaderCacheControl, "public, max-age=31536000, immutable")
	case path == "/" || isSPARoute(path):
		c.Set(fiber.HeaderCacheControl, "no-cache")
	default:
		c.Set(fiber.HeaderCacheControl, "public, max-age=86400")
	}

	return nil
}

// isSPARoute reports whether path is owned by the Vue router - an
// exact spaRoutePrefixes entry or a subpath of one. Those responses
// carry the index.html shell, never a static file.
func isSPARoute(path string) bool {
	for _, r := range spaRoutePrefixes {
		if path == r || strings.HasPrefix(path, r+"/") {
			return true
		}
	}

	return false
}
