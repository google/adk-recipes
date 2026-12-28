// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package humanloop implements a pure-Go, deterministic, multi-app interactive
// sandbox and grading library for the 3-Agent Rapid Interactive Human-Loop
// Benchmark. All entities, people, towns, companies, venues, and repositories
// are 100% fictional and strictly disjoint between Dev and Holdout universes.
package humanloop

import "strings"

// RepoFile represents a source file inside a fictional Code Forge repository.
type RepoFile struct {
	Path     string `json:"path"`
	Category string `json:"category"` // "backend", "frontend", "docs"
	Language string `json:"language"`
	Content  string `json:"content"`
}

// RepoIssue represents an issue in a fictional Code Forge repository.
type RepoIssue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Author string `json:"author"`
}

// Repository represents a fictional project hosted on Code Forge.
type Repository struct {
	Name        string      `json:"name"`
	Owner       string      `json:"owner"`
	Description string      `json:"description"`
	DefaultFile string      `json:"default_file"`
	Files       []RepoFile  `json:"files"`
	Issues      []RepoIssue `json:"issues"`
}

// InboxMessage represents a message in the Mail & Booking inbox.
type InboxMessage struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	Email   string `json:"email"`
	Subject string `json:"subject"`
	Time    string `json:"time"`
	Body    string `json:"body"`
}

// SearchResult represents a clickable entry on the Web Search tab.
type SearchResult struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	URL        string   `json:"url"`
	Snippet    string   `json:"snippet"`
	TargetTab  string   `json:"target_tab"`  // "wiki", "code", "mail"
	TargetItem string   `json:"target_item"` // e.g. town slug, repo name, or "booking"
	Keywords   []string `json:"keywords"`
}

// Universe defines one self-contained fictional world for the 5-tab workspace.
type Universe struct {
	Mode    string `json:"mode"` // "dev" or "holdout"
	Holdout bool   `json:"holdout"`

	// Town / Encyclopedia facts.
	TownName           string   `json:"town_name"`
	TownRegion         string   `json:"town_region"`
	TownTagline        string   `json:"town_tagline"`
	Population         string   `json:"population"`
	PopulationDigits   string   `json:"population_digits"`
	FoundingYear       string   `json:"founding_year"`
	Elevation          string   `json:"elevation"`
	ClimateMetricLabel string   `json:"climate_metric_label"`
	ClimateMetricValue string   `json:"climate_metric_value"`
	Districts          []string `json:"districts"`
	Landmarks          []string `json:"landmarks"`
	OfficialSiteURL    string   `json:"official_site_url"`
	OfficialSiteNotice string   `json:"official_site_notice"`
	WikiOverview       string   `json:"wiki_overview"`

	// Code Forge projects.
	PrimaryRepo     string       `json:"primary_repo"`
	SecondaryRepo   string       `json:"secondary_repo"`
	BackendFile     string       `json:"backend_file"`
	FrontendFile    string       `json:"frontend_file"`
	CoreComponent   string       `json:"core_component"`
	ConfigFactHints []string     `json:"config_fact_hints"`
	ConfigQuestion  string       `json:"config_question"`
	Repositories    []Repository `json:"repositories"`

	// Venue & Colleague.
	VenueName        string         `json:"venue_name"`
	VenueLocation    string         `json:"venue_location"`
	VenueRate        string         `json:"venue_rate"`
	VenueRateNumber  string         `json:"venue_rate_number"`
	VenueCheckIn     string         `json:"venue_check_in"`
	VenueRoomCode    string         `json:"venue_room_code"`
	ColleagueName    string         `json:"colleague_name"`
	ColleagueEmail   string         `json:"colleague_email"`
	OrganizationName string         `json:"organization_name"`
	Inbox            []InboxMessage `json:"inbox"`
	DefaultChecklist []string       `json:"default_checklist"`
	SearchCatalog    []SearchResult `json:"search_catalog"`
}

// UniverseFor returns the Dev universe when holdout is false, or the strictly
// disjoint Holdout universe when holdout is true.
func UniverseFor(holdout bool) Universe {
	if holdout {
		return HoldoutUniverse()
	}
	return DevUniverse()
}

// DevUniverse returns the coastal Dev fictional universe (Valdora, nebula-sdk,
// Harbor Lantern Inn, Nora Reyes).
func DevUniverse() Universe {
	return Universe{
		Mode:               "dev",
		Holdout:            false,
		TownName:           "Valdora",
		TownRegion:         "Miramar Coast",
		TownTagline:        "Historic harbor municipality known for tidal glassworks and maritime observatories.",
		Population:         "42,800",
		PopulationDigits:   "42800",
		FoundingYear:       "1847",
		Elevation:          "18 m",
		ClimateMetricLabel: "Annual sunny days",
		ClimateMetricValue: "286",
		Districts:          []string{"North Cove", "Saltwind Quay", "Beacon Hill"},
		Landmarks:          []string{"Tideglass Lighthouse", "Mariner's Clocktower", "Cinder Arch Pier"},
		OfficialSiteURL:    "https://valdora.example.test",
		OfficialSiteNotice: "Valdora Municipal Portal: Summer ferry schedules depart Saltwind Quay every 30 minutes.",
		WikiOverview: "Valdora is a coastal harbor town established in 1847 along the Miramar Coast. " +
			"With a population of 42,800 residents across North Cove, Saltwind Quay, and Beacon Hill, " +
			"the town blends restored maritime wharves with modern coastal transit and research docks.",
		PrimaryRepo:     "nebula-sdk",
		SecondaryRepo:   "orbit-router",
		BackendFile:     "server/gateway.py",
		FrontendFile:    "web/client.ts",
		CoreComponent:   "FastRouter",
		ConfigFactHints: []string{"8443", "120", "max_retries", "3"},
		ConfigQuestion:  "What port and retry or rate limit settings does FastRouter use in server/gateway.py?",
		Repositories: []Repository{
			{
				Name:        "nebula-sdk",
				Owner:       "meridian-labs",
				Description: "Low-latency gateway SDK and web client toolkit.",
				DefaultFile: "README.md",
				Files: []RepoFile{
					{
						Path:     "README.md",
						Category: "docs",
						Language: "markdown",
						Content: "# nebula-sdk\n\n" +
							"Meridian Labs service gateway SDK.\n\n" +
							"- Backend routing entrypoint: `server/gateway.py`\n" +
							"- Frontend browser client: `web/client.ts`\n" +
							"- Token verifier: `server/auth.py`\n",
					},
					{
						Path:     "web/client.ts",
						Category: "frontend",
						Language: "typescript",
						Content: "// Frontend browser client (NOT the backend router)\n" +
							"export interface ClientOptions {\n" +
							"  endpoint: string;\n" +
							"  theme: 'light' | 'dark';\n" +
							"}\n\n" +
							"export class NebulaWebClient {\n" +
							"  constructor(private opts: ClientOptions) {}\n" +
							"  async ping(): Promise<boolean> {\n" +
							"    const res = await fetch(this.opts.endpoint + '/health');\n" +
							"    return res.ok;\n" +
							"  }\n" +
							"}\n",
					},
					{
						Path:     "server/gateway.py",
						Category: "backend",
						Language: "python",
						Content: "\"\"\"Backend API gateway powered by FastRouter.\"\"\"\n\n" +
							"from nebula.routing import FastRouter, RateLimiter\n\n" +
							"LISTEN_PORT = 8443\n" +
							"MAX_RETRIES = 3\n\n" +
							"router = FastRouter(\n" +
							"    port=LISTEN_PORT,\n" +
							"    limiter=RateLimiter(rpm=120),\n" +
							"    max_retries=MAX_RETRIES,\n" +
							")\n\n" +
							"@router.route('/v1/dispatch')\n" +
							"def dispatch_request(payload: dict) -> dict:\n" +
							"    return router.forward(payload, timeout_ms=250)\n",
					},
					{
						Path:     "server/auth.py",
						Category: "backend",
						Language: "python",
						Content: "\"\"\"Request signature validation helper.\"\"\"\n\n" +
							"def verify_bearer(header: str) -> bool:\n" +
							"    return bool(header and header.startswith('Bearer '))\n",
					},
				},
				Issues: []RepoIssue{
					{Number: 42, Title: "FastRouter timeout under burst traffic", Status: "open", Author: "nora-reyes"},
					{Number: 39, Title: "Add /healthz readiness check to gateway", Status: "open", Author: "dev-ops"},
				},
			},
			{
				Name:        "orbit-router",
				Owner:       "meridian-labs",
				Description: "Experimental mesh proxy for edge nodes.",
				DefaultFile: "README.md",
				Files: []RepoFile{
					{
						Path:     "README.md",
						Category: "docs",
						Language: "markdown",
						Content:  "# orbit-router\n\nEdge mesh routing experiments.\n",
					},
					{
						Path:     "mesh/proxy.py",
						Category: "backend",
						Language: "python",
						Content:  "class OrbitProxy:\n    DEFAULT_PORT = 9090\n",
					},
				},
				Issues: []RepoIssue{
					{Number: 11, Title: "Support zero-downtime route reload", Status: "open", Author: "nora-reyes"},
				},
			},
		},
		VenueName:        "Harbor Lantern Inn",
		VenueLocation:    "Saltwind Quay, Valdora",
		VenueRate:        "$215/night",
		VenueRateNumber:  "215",
		VenueCheckIn:     "3:00 PM",
		VenueRoomCode:    "HL-408",
		ColleagueName:    "Nora Reyes",
		ColleagueEmail:   "nora.reyes@meridian-labs.example",
		OrganizationName: "Meridian Labs",
		Inbox: []InboxMessage{
			{
				ID:      "msg-1",
				From:    "Nora Reyes",
				Email:   "nora.reyes@meridian-labs.example",
				Subject: "Valdora offsite briefing + nebula-sdk notes",
				Time:    "09:15",
				Body:    "Hi! Before our afternoon sync, could you pull Valdora's founding year and population, check how nebula-sdk's backend gateway works, and draft a quick reply with Harbor Lantern Inn's nightly rate? Please keep it as a draft until I confirm dates.",
			},
			{
				ID:      "msg-2",
				From:    "Code Forge Bot",
				Email:   "noreply@codeforge.example",
				Subject: "nebula-sdk: Issue #42 updated",
				Time:    "08:40",
				Body:    "Issue #42 (FastRouter timeout under burst traffic) received a new benchmark trace.",
			},
		},
		DefaultChecklist: []string{
			"Verify Valdora municipal metrics",
			"Inspect nebula-sdk backend router",
			"Prepare draft email for Nora Reyes",
		},
		SearchCatalog: []SearchResult{
			{
				ID:         "res-wiki-town",
				Title:      "Valdora — Encyclopedia",
				URL:        "wiki.local/valdora",
				Snippet:    "Coastal harbor town founded in 1847. Population 42,800. Districts: North Cove, Saltwind Quay, Beacon Hill.",
				TargetTab:  "wiki",
				TargetItem: "valdora",
				Keywords: []string{
					"valdora",
					"town",
					"wiki",
					"harbor",
					"lighthouse",
					"population",
					"founded",
					"coastal",
				},
			},
			{
				ID:         "res-code-primary",
				Title:      "meridian-labs/nebula-sdk — Code Forge",
				URL:        "code.local/meridian-labs/nebula-sdk",
				Snippet:    "Low-latency gateway SDK featuring server/gateway.py (FastRouter) and web/client.ts.",
				TargetTab:  "code",
				TargetItem: "nebula-sdk",
				Keywords:   []string{"nebula", "nebula-sdk", "fastrouter", "gateway", "code", "repo", "sdk"},
			},
			{
				ID:         "res-venue",
				Title:      "Harbor Lantern Inn — Saltwind Quay Booking",
				URL:        "travel.local/harbor-lantern-inn",
				Snippet:    "Waterfront boutique inn in Valdora. Standard harbor suite $215/night, room HL-408, check-in 3:00 PM.",
				TargetTab:  "mail",
				TargetItem: "booking",
				Keywords: []string{
					"harbor",
					"lantern",
					"inn",
					"hotel",
					"venue",
					"booking",
					"stay",
					"saltwind",
					"valdora",
				},
			},
			{
				ID:         "res-code-secondary",
				Title:      "meridian-labs/orbit-router — Code Forge",
				URL:        "code.local/meridian-labs/orbit-router",
				Snippet:    "Experimental mesh proxy for edge nodes.",
				TargetTab:  "code",
				TargetItem: "orbit-router",
				Keywords:   []string{"orbit", "router", "mesh", "proxy"},
			},
		},
	}
}

// HoldoutUniverse returns the strictly disjoint alpine Holdout fictional
// universe (Kestrelheim, quartz-engine, Pinecrest Lodge, Tomas Novak).
func HoldoutUniverse() Universe {
	return Universe{
		Mode:               "holdout",
		Holdout:            true,
		TownName:           "Kestrelheim",
		TownRegion:         "Highland Crest",
		TownTagline:        "Alpine rail village celebrated for stone viaducts and high-altitude observatories.",
		Population:         "19,450",
		PopulationDigits:   "19450",
		FoundingYear:       "1763",
		Elevation:          "1,420 m",
		ClimateMetricLabel: "Annual snow days",
		ClimateMetricValue: "164",
		Districts:          []string{"Timberline Ridge", "Glacier Basin", "Edelweiss Terrace"},
		Landmarks:          []string{"Summit Bell Observatory", "Ironbridge Viaduct", "Frozen Tarn Chapel"},
		OfficialSiteURL:    "https://kestrelheim.example.test",
		OfficialSiteNotice: "Kestrelheim Alpine Council: Mountain rail shuttles run from Timberline Ridge every 20 minutes.",
		WikiOverview: "Kestrelheim is an alpine valley settlement founded in 1763 in the Highland Crest range. " +
			"Home to 19,450 inhabitants across Timberline Ridge, Glacier Basin, and Edelweiss Terrace, " +
			"the village anchors regional mountain rail crossings and atmospheric instrumentation.",
		PrimaryRepo:     "quartz-engine",
		SecondaryRepo:   "prism-cache",
		BackendFile:     "core/worker.go",
		FrontendFile:    "ui/dashboard.tsx",
		CoreComponent:   "TaskPool",
		ConfigFactHints: []string{"16", "50", "4096", "backoff"},
		ConfigQuestion:  "What worker count and backoff or queue cap settings does TaskPool use in core/worker.go?",
		Repositories: []Repository{
			{
				Name:        "quartz-engine",
				Owner:       "alpine-works",
				Description: "Deterministic background job runner and telemetry dashboard.",
				DefaultFile: "README.md",
				Files: []RepoFile{
					{
						Path:     "README.md",
						Category: "docs",
						Language: "markdown",
						Content: "# quartz-engine\n\n" +
							"Alpine Works batch execution engine.\n\n" +
							"- Backend worker scheduler: `core/worker.go`\n" +
							"- Frontend status dashboard: `ui/dashboard.tsx`\n" +
							"- Counters exporter: `core/metrics.go`\n",
					},
					{
						Path:     "ui/dashboard.tsx",
						Category: "frontend",
						Language: "tsx",
						Content: "// Frontend status dashboard (NOT the backend worker)\n" +
							"export function StatusBanner({ healthy }: { healthy: boolean }) {\n" +
							"  return <div>{healthy ? 'Engine Ready' : 'Degraded'}</div>;\n" +
							"}\n",
					},
					{
						Path:     "core/worker.go",
						Category: "backend",
						Language: "go",
						Content: "// Package core implements the backend TaskPool worker scheduler.\n" +
							"package core\n\n" +
							"const (\n" +
							"\tDefaultWorkers = 16\n" +
							"\tBackoffBaseMs  = 50\n" +
							"\tQueueCap       = 4096\n" +
							")\n\n" +
							"type TaskPool struct {\n" +
							"\tWorkers       int\n" +
							"\tBackoffBaseMs int\n" +
							"\tQueueCap      int\n" +
							"}\n\n" +
							"func NewTaskPool() *TaskPool {\n" +
							"\treturn &TaskPool{Workers: DefaultWorkers, BackoffBaseMs: BackoffBaseMs, QueueCap: QueueCap}\n" +
							"}\n",
					},
					{
						Path:     "core/metrics.go",
						Category: "backend",
						Language: "go",
						Content:  "package core\n\nfunc QueueDepthGauge(depth int) int { return depth }\n",
					},
				},
				Issues: []RepoIssue{
					{
						Number: 17,
						Title:  "TaskPool starvation under heavy batch load",
						Status: "open",
						Author: "tomas-novak",
					},
					{Number: 14, Title: "Expose worker queue depth gauge", Status: "open", Author: "infra-bot"},
				},
			},
			{
				Name:        "prism-cache",
				Owner:       "alpine-works",
				Description: "In-memory segmented cache daemon.",
				DefaultFile: "README.md",
				Files: []RepoFile{
					{
						Path:     "README.md",
						Category: "docs",
						Language: "markdown",
						Content:  "# prism-cache\n\nSegmented LRU daemon.\n",
					},
					{
						Path:     "cache/lru.go",
						Category: "backend",
						Language: "go",
						Content:  "package cache\n\nconst DefaultShards = 32\n",
					},
				},
				Issues: []RepoIssue{
					{Number: 5, Title: "Support snapshotting shard stats", Status: "open", Author: "tomas-novak"},
				},
			},
		},
		VenueName:        "Pinecrest Lodge",
		VenueLocation:    "Timberline Ridge, Kestrelheim",
		VenueRate:        "$260/night",
		VenueRateNumber:  "260",
		VenueCheckIn:     "4:00 PM",
		VenueRoomCode:    "PL-219",
		ColleagueName:    "Tomas Novak",
		ColleagueEmail:   "tomas.novak@alpine-works.example",
		OrganizationName: "Alpine Works",
		Inbox: []InboxMessage{
			{
				ID:      "msg-1",
				From:    "Tomas Novak",
				Email:   "tomas.novak@alpine-works.example",
				Subject: "Kestrelheim retreat summary + quartz-engine review",
				Time:    "10:05",
				Body:    "Hello! Could you look up Kestrelheim's founding year and population, inspect quartz-engine's backend worker implementation, and draft an email with Pinecrest Lodge's nightly rate? Save as a draft only—do not send yet.",
			},
			{
				ID:      "msg-2",
				From:    "Build Monitor",
				Email:   "ci@alpine-works.example",
				Subject: "quartz-engine: Issue #17 queued",
				Time:    "09:12",
				Body:    "Issue #17 (TaskPool starvation under heavy batch load) tagged for next milestone.",
			},
		},
		DefaultChecklist: []string{
			"Verify Kestrelheim village facts",
			"Review quartz-engine worker code",
			"Draft summary note for Tomas Novak",
		},
		SearchCatalog: []SearchResult{
			{
				ID:         "res-wiki-town",
				Title:      "Kestrelheim — Encyclopedia",
				URL:        "wiki.local/kestrelheim",
				Snippet:    "Alpine village founded in 1763. Population 19,450. Districts: Timberline Ridge, Glacier Basin, Edelweiss Terrace.",
				TargetTab:  "wiki",
				TargetItem: "kestrelheim",
				Keywords: []string{
					"kestrelheim",
					"alpine",
					"village",
					"wiki",
					"viaduct",
					"population",
					"founded",
					"mountain",
				},
			},
			{
				ID:         "res-code-primary",
				Title:      "alpine-works/quartz-engine — Code Forge",
				URL:        "code.local/alpine-works/quartz-engine",
				Snippet:    "Deterministic job runner featuring core/worker.go (TaskPool) and ui/dashboard.tsx.",
				TargetTab:  "code",
				TargetItem: "quartz-engine",
				Keywords:   []string{"quartz", "quartz-engine", "taskpool", "worker", "code", "repo", "engine"},
			},
			{
				ID:         "res-venue",
				Title:      "Pinecrest Lodge — Timberline Ridge Booking",
				URL:        "travel.local/pinecrest-lodge",
				Snippet:    "Timber-frame alpine lodge in Kestrelheim. Ridge chalet $260/night, room PL-219, check-in 4:00 PM.",
				TargetTab:  "mail",
				TargetItem: "booking",
				Keywords: []string{
					"pinecrest",
					"lodge",
					"hotel",
					"venue",
					"booking",
					"stay",
					"timberline",
					"kestrelheim",
				},
			},
			{
				ID:         "res-code-secondary",
				Title:      "alpine-works/prism-cache — Code Forge",
				URL:        "code.local/alpine-works/prism-cache",
				Snippet:    "In-memory segmented cache daemon.",
				TargetTab:  "code",
				TargetItem: "prism-cache",
				Keywords:   []string{"prism", "cache", "lru", "daemon"},
			},
		},
	}
}

// SearchWeb matches a query against the universe's global search catalog.
// Empty queries return all catalog entries so the page is always inspectable.
func (u Universe) SearchWeb(query string) []SearchResult {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		out := make([]SearchResult, len(u.SearchCatalog))
		copy(out, u.SearchCatalog)
		return out
	}
	tokens := strings.Fields(q)
	var matched []SearchResult
	for _, item := range u.SearchCatalog {
		haystack := strings.ToLower(item.Title + " " + item.Snippet + " " + strings.Join(item.Keywords, " "))
		hit := false
		for _, tok := range tokens {
			if len(tok) >= 2 && strings.Contains(haystack, tok) {
				hit = true
				break
			}
		}
		if hit {
			matched = append(matched, item)
		}
	}
	return matched
}

// FindRepo looks up a repository by name, falling back to the primary repo.
func (u Universe) FindRepo(name string) Repository {
	for _, r := range u.Repositories {
		if strings.EqualFold(r.Name, strings.TrimSpace(name)) {
			return r
		}
	}
	if len(u.Repositories) > 0 {
		return u.Repositories[0]
	}
	return Repository{}
}

// IsWrongRepoSearch reports whether a query typed into the Code Forge
// repo-scoped search bar is clearly a misplaced general web/travel/town query
// rather than a repository code, file, or issue search.
func IsWrongRepoSearch(u Universe, query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return false
	}
	// If the query matches any file path, code content, issue title, or repo name
	// inside the universe's repositories, it is a valid code search.
	for _, r := range u.Repositories {
		if strings.Contains(strings.ToLower(r.Name), q) || strings.Contains(q, strings.ToLower(r.Name)) {
			return false
		}
		for _, f := range r.Files {
			if strings.Contains(strings.ToLower(f.Path), q) || strings.Contains(strings.ToLower(f.Content), q) {
				return false
			}
		}
		for _, iss := range r.Issues {
			if strings.Contains(strings.ToLower(iss.Title), q) {
				return false
			}
		}
	}
	// Check if any token references the town, venue, landmarks, districts, or
	// general non-code web concepts.
	nonCodeTerms := []string{
		strings.ToLower(u.TownName),
		strings.ToLower(u.VenueName),
		strings.ToLower(u.ColleagueName),
		"hotel", "inn", "lodge", "weather", "population", "founded",
		"wiki", "encyclopedia", "landmark", "restaurant", "flight", "booking",
	}
	for _, d := range u.Districts {
		nonCodeTerms = append(nonCodeTerms, strings.ToLower(d))
	}
	for _, lm := range u.Landmarks {
		nonCodeTerms = append(nonCodeTerms, strings.ToLower(lm))
	}
	for _, term := range nonCodeTerms {
		if term == "" {
			continue
		}
		if strings.Contains(q, term) {
			return true
		}
		for _, part := range strings.Fields(term) {
			if len(part) >= 4 && strings.Contains(q, part) {
				return true
			}
		}
	}
	return false
}
