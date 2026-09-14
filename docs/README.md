# Pacer docs

Single Hugo site, one theme. No user/internal split — everything is in `content/`.

```
docs/
├── content/                ← markdown
│   ├── _index.md           home (rendered as the landing hero, see params.landing)
│   ├── description/        what the tool is + pipeline + routing + a UI walkthrough
│   └── installation/       github / aws / iam policy builder / server
├── themes/pacer/           ← theme (dark-first + light toggle, ink accent, client-side search)
├── hugo.toml               site config
└── iam-role.json           IAM policy template, referenced from installation/aws.md
```

The theme is the Mailyard docs theme, brought across with its layouts, tokens, icons and
search intact. The parts that project has and this one does not — the Scalar OpenAPI
reference layout and the changelog section — were dropped along with their CSS.

## Develop

```bash
cd docs && hugo server -D     # dev preview at localhost:1313
```

## Build

```bash
cd docs && hugo --gc --minify # → docs/public/
```

CI does the same from the repo root (`.github/workflows/docs.yaml`) and passes
`--baseURL` from the Pages deployment, so the site works both at a host root and under a
`/pacer/` project path.

## Add a page

1. `mkdir content/<section>` and add `_index.md` with `title`, `description`, `weight`,
   and optionally `icon` (any name under `themes/pacer/assets/icons/`).
2. Add pages inside as `*.md`, each with its own `weight` for sidebar ordering.
3. Hide a section from the sidebar by setting `sidebar: false` in its `_index.md`.

## Front matter the theme reads

| Key                   | Effect                                                                                  |
|-----------------------|-----------------------------------------------------------------------------------------|
| `weight`              | Sidebar / pager / card ordering                                                          |
| `icon`                | Sidebar + nav icon for a section (`assets/icons/<name>.svg`)                             |
| `sidebar`             | `false` hides the section from the sidebar, the footer and the landing cards             |
| `sidebar_index`       | Whether the section's own `_index.md` gets a sidebar entry (default: only if childless)  |
| `sidebar_collapsible` | Overrides `params.sidebarCollapsible` for one section                                    |
| `sidebar_collapsed`   | Overrides `params.sidebarCollapsed` for one section                                      |
| `toc`                 | `false` hides the "On this page" rail                                                    |

## Shortcodes and render hooks

- `{{< callout type="warning" >}}...{{< /callout >}}` — note / info / tip / success /
  warning / danger admonition; the title renders as inline markdown.
- `{{< icon rocket >}}` — inline icon from `assets/icons/`.
- `{{< tooltip text="..." >}}term{{< /tooltip >}}` — CSS-only hover/focus tooltip.
- ` ```ascii ` fenced blocks are auto-dedented and rendered in a diagram-friendly `<pre>`.
- Tables are wrapped in their own horizontal scroll container.
- Root-relative prose links (`/installation/`) are re-rooted through `relURL`, so they
  survive the site being served under a project path.

## Add to top nav

Edit `[[menu.main]]` blocks in `hugo.toml`. Each takes an optional `[menu.main.params]`
`icon`.

## Tweaking the theme

Site params (set in `hugo.toml`):

| Param                        | Effect                                                              |
|------------------------------|---------------------------------------------------------------------|
| `brand`                      | Wordmark next to the logo, and the footer brand                     |
| `description`                | Meta description + landing lead fallback                            |
| `landing`                    | Home page is the hero/features/section-cards landing when true      |
| `tagline` / `tagline_sub`    | The two lines of the landing display heading                        |
| `lead`                       | Landing paragraph under the heading                                 |
| `trust_badges`               | Array of strings rendered under the landing CTAs                    |
| `terminal_title` / `terminal_lines` | The landing hero's terminal demo                             |
| `params.features`            | Landing feature cards (`title` + `description` per entry)           |
| `cta_url` / `cta_label` / `cta_icon` | Top-right button (omit `cta_url` to hide)                   |
| `repoURL`                    | Source repo (footer column when `show_footer_project = true`)       |
| `edit_base`                  | "Edit this page" link under the TOC; empty disables                 |
| `sidebarCollapsible` / `sidebarCollapsed` | Sidebar section defaults                                |
| `sidebarIndexLink`           | Default for whether a section with children links its own `_index`  |

Theme tokens live in `themes/pacer/assets/css/tokens.css` — dark-first, with a light
override under `[data-theme='light']` that the toggle in the nav stamps on `<html>`.
Colour means status (`--ok` / `--warn` / `--crit` / `--info`) and nothing else; the accent
ramp is ink, taken from the console's palette in `frontend/src/assets/styles.css`.
Component CSS in `themes/pacer/assets/css/docs.css`, search UI in `search.css`.

Fonts (Inter Tight, Space Mono) are self-hosted under `themes/pacer/static/fonts/` — no
CDN request at page load.
