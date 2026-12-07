package config

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config is the full runtime configuration, resolved from the environment.
type Config struct {
	GitHub    GitHub
	Bot       Bot
	LLM       LLM
	Context   Context
	Research  Research
	Dashboard Dashboard
	Store     Store
	RateLimit RateLimit
	Log       Log
}

type GitHub struct {
	Token          string
	AppID          int64
	PrivateKeyPEM  string
	InstallationID int64
	BaseURL        string
	Repos          []string
	IgnoreRepos    map[string]struct{}
}

type Bot struct {
	Handle          string
	RepoURL         string
	AutoApprove     bool
	AutoMerge       bool
	AutoMergeMethod string
	SkipDrafts      bool
	RecheckUpdated  bool
	PollInterval    time.Duration
	WebhookSecret   string
	Address         string
	Workers         int
	QueueSize       int
	IgnorePatterns  []string
	MaxFiles        int
	MaxLinesPerFile int
	// TrustedLogins lists GitHub logins that may run privileged bot commands
	// even when they are not OWNER/MEMBER/COLLABORATOR on the repository. The
	// list is matched case-insensitively. Use this for service bots or
	// out-of-org maintainers; never include public human accounts.
	TrustedLogins []string
	// WatermarkFile is where polling mode persists its per-repository comment
	// watermark and processed-comment dedupe set, so a restart does not replay
	// historical commands and an edited comment never runs twice. Defaults to
	// poller-watermark.json next to the database (DB_PATH). Set
	// POLLER_WATERMARK_FILE to override; an empty value disables persistence.
	WatermarkFile string
}

type LLM struct {
	BaseURL         string
	APIKey          string
	Models          []string
	Timeout         time.Duration
	MaxTokens       int
	Temperature     float64
	ChunkChars      int
	MaxFindings     int
	ReasoningEffort string
	// AllowedHosts lists extra hosts that may receive the API key even
	// though they are not in the built-in provider list. Entries are bare
	// hostnames ("llm.corp.example") or suffix patterns ("*.corp.example").
	// The list comes from LLM_ALLOWED_HOSTS; see ValidateEndpointURL for the
	// exact rules. An empty list falls back to LLM_ALLOWED_HOSTS so
	// embedders that build config literals keep the documented escape hatch.
	AllowedHosts []string
}

// Context controls repository-wide retrieval.
type Context struct {
	Mode          string
	Fetch         string
	CacheDir      string
	MaxChars      int
	MaxTotalChars int
	MaxFiles      int
	MaxFileKB     int
	MaxRepoMB     int
	CacheRows     int
	RatioMax      float64
	MinDiffChars  int
	Timeout       time.Duration
	Workers       int
	Languages     []string
	// Learnings and SimHash are tri-state: nil means "not configured", which
	// keeps the documented default (both on). They are pointers so a
	// zero-value Context built by an embedder or a test cannot silently
	// switch the feature off.
	Learnings *bool
	SimHash   *bool
}

// LearningsEnabled reports whether stored learnings are injected into review
// prompts. Unset keeps the documented default (on).
func (c Context) LearningsEnabled() bool { return c.Learnings == nil || *c.Learnings }

// SimHashEnabled reports whether similar-code detection is used. Unset keeps
// the documented default (on).
func (c Context) SimHashEnabled() bool { return c.SimHash == nil || *c.SimHash }

// DefaultContext is the documented default for repository context retrieval.
// Load and WithDefaults both use it so an unset field always resolves to the
// same value.
func DefaultContext() Context {
	on := true
	return Context{
		Mode: "off", Fetch: "auto", CacheDir: ".ekravo-context",
		MaxChars: 10_000, MaxTotalChars: 30_000, MaxFiles: 8, MaxFileKB: 512,
		MaxRepoMB: 200, CacheRows: 200_000, RatioMax: 0.35, MinDiffChars: 400,
		Timeout:   20 * time.Second,
		Learnings: &on, SimHash: &on,
	}
}

// WithDefaults fills every unset field with its documented default. A zero
// value means "not configured": a Config literal built by a test or an
// embedder must keep the production defaults instead of switching every bound
// to zero.
func (c Context) WithDefaults() Context {
	d := DefaultContext()
	if c.Mode != "" {
		d.Mode = c.Mode
	}
	if c.Fetch != "" {
		d.Fetch = c.Fetch
	}
	if c.CacheDir != "" {
		d.CacheDir = c.CacheDir
	}
	if c.MaxChars > 0 {
		d.MaxChars = c.MaxChars
	}
	if c.MaxTotalChars > 0 {
		d.MaxTotalChars = c.MaxTotalChars
	}
	if c.MaxFiles > 0 {
		d.MaxFiles = c.MaxFiles
	}
	if c.MaxFileKB > 0 {
		d.MaxFileKB = c.MaxFileKB
	}
	if c.MaxRepoMB > 0 {
		d.MaxRepoMB = c.MaxRepoMB
	}
	if c.CacheRows > 0 {
		d.CacheRows = c.CacheRows
	}
	if c.RatioMax > 0 {
		d.RatioMax = c.RatioMax
	}
	if c.MinDiffChars > 0 {
		d.MinDiffChars = c.MinDiffChars
	}
	if c.Timeout > 0 {
		d.Timeout = c.Timeout
	}
	if c.Workers > 0 {
		d.Workers = c.Workers
	}
	if len(c.Languages) > 0 {
		d.Languages = append([]string(nil), c.Languages...)
	}
	if c.Learnings != nil {
		d.Learnings = c.Learnings
	}
	if c.SimHash != nil {
		d.SimHash = c.SimHash
	}
	return d
}

// Research controls the hosted web lookup used to verify external claims.
type Research struct {
	Enabled    bool
	MaxQueries int
	Timeout    time.Duration
	MaxResults int
}

// Dashboard controls the embedded review dashboard.
type Dashboard struct {
	Enabled bool
	Token   string
	// MetricsToken is the bearer credential for /metrics. When empty the
	// dashboard token is used instead, so an operator who already protects the
	// dashboard needs no extra configuration. /metrics is always served while
	// the process is up: disabling the dashboard must not blind monitoring.
	MetricsToken string
	// PublicOrigin is the externally visible origin of this deployment
	// ("https://review.example.com"). Behind a TLS-terminating proxy r.Host is
	// the internal upstream address, so the CSRF origin check needs the public
	// origin to compare against.
	PublicOrigin string
}

type Store struct {
	Path            string
	LegacyStateFile string
}

// Rate-limit defaults. They are exported so the HTTP server and the docs share
// one source of truth.
const (
	DefaultRateLimitPerMinute = 60
	DefaultRateLimitBurst     = 20
)

// RateLimit bounds how often one caller may drive the bot. It applies to
// dashboard writes (keyed by the connection's remote address) and to bot
// commands (keyed by the GitHub login of the commenter). /metrics and the health
// endpoints are never rate-limited, so monitoring keeps working during an
// abuse burst.
type RateLimit struct {
	// Enabled is tri-state: nil keeps the documented default (on), so a Config
	// literal built by an embedder or a test cannot silently switch the limiter
	// off.
	Enabled   *bool
	PerMinute int
	Burst     int
}

// LimitsEnabled reports whether the limiter runs. Unset keeps the default (on).
func (r RateLimit) LimitsEnabled() bool { return r.Enabled == nil || *r.Enabled }

// PerMinuteOrDefault is the sustained per-caller request rate.
func (r RateLimit) PerMinuteOrDefault() int {
	if r.PerMinute > 0 {
		return r.PerMinute
	}
	return DefaultRateLimitPerMinute
}

// BurstOrDefault is how many requests one caller may make back to back.
func (r RateLimit) BurstOrDefault() int {
	if r.Burst > 0 {
		return r.Burst
	}
	return DefaultRateLimitBurst
}

type Log struct {
	Level  string
	Format string
}

const defaultIgnorePatterns = "*.lock,package-lock.json,yarn.lock,pnpm-lock.yaml," +
	"*.min.js,*.min.css,*.map,dist/*,build/*,.next/*,__pycache__/*,vendor/*"

// Load reads .env (if present) and then the process environment.
func Load() (*Config, error) {
	if err := loadDotEnv(".env"); err != nil {
		return nil, err
	}

	c := &Config{
		GitHub: GitHub{
			Token:          os.Getenv("GITHUB_TOKEN"),
			AppID:          envInt64("GITHUB_APP_ID", 0),
			InstallationID: envInt64("GITHUB_APP_INSTALLATION_ID", 0),
			BaseURL:        envString("GITHUB_API_URL", "https://api.github.com"),
			Repos:          envList("GITHUB_REPO"),
			IgnoreRepos:    setOf(envList("IGNORE_REPOS")),
		},
		Bot: Bot{
			Handle:          envString("BOT_HANDLE", "ekravo-review"),
			RepoURL:         envString("REPO_URL", "https://github.com/ekravo/Ekravo-review"),
			AutoApprove:     envBool("AUTO_APPROVE", false),
			AutoMerge:       envBool("AUTO_MERGE", false),
			AutoMergeMethod: strings.ToLower(envString("AUTO_MERGE_METHOD", "merge")),
			SkipDrafts:      envBool("SKIP_DRAFT_PRS", true),
			RecheckUpdated:  envBool("RECHECK_UPDATED_PRS", true),
			PollInterval:    envDuration("POLL_INTERVAL", 300*time.Second),
			WebhookSecret:   os.Getenv("WEBHOOK_SECRET"),
			Address:         envString("ADDR", fmt.Sprintf(":%d", envInt("WEBHOOK_PORT", 8090))),
			Workers:         envInt("WORKERS", 4),
			QueueSize:       envInt("QUEUE_SIZE", 100),
			IgnorePatterns:  envListDefault("IGNORE_FILE_PATTERNS", defaultIgnorePatterns),
			MaxFiles:        envInt("MAX_FILES_IN_DIFF", 100),
			MaxLinesPerFile: envInt("MAX_LINES_PER_FILE", 2000),
			TrustedLogins:   envList("BOT_TRUSTED_LOGINS"),
			WatermarkFile:   envString("POLLER_WATERMARK_FILE", ""),
		},
		LLM: LLM{
			BaseURL: envString("LLM_BASE_URL", "https://ekravo.com/v1"),
			APIKey:  os.Getenv("LLM_API_KEY"), Models: envListDefault("LLM_MODELS", "deepseek-api/deepseek-flash,deepseek/deepseek-v4-flash,openrouter/free"),
			Timeout:         envDuration("LLM_TIMEOUT", 180*time.Second),
			MaxTokens:       envInt("LLM_MAX_TOKENS", 4096),
			Temperature:     envFloat("LLM_TEMPERATURE", 0.1),
			ChunkChars:      envInt("LLM_CHUNK_CHARS", 120_000),
			MaxFindings:     envInt("MAX_FINDINGS", 25),
			ReasoningEffort: strings.ToLower(envString("LLM_REASONING_EFFORT", "none")),
			AllowedHosts:    envList("LLM_ALLOWED_HOSTS"),
		}, Context: Context{
			Mode:          strings.ToLower(envString("CONTEXT_MODE", "off")),
			Fetch:         strings.ToLower(envString("CONTEXT_FETCH", "auto")),
			CacheDir:      envString("CONTEXT_CACHE_DIR", ".ekravo-context"),
			MaxChars:      envInt("CONTEXT_MAX_CHARS", 10_000),
			MaxTotalChars: envInt("CONTEXT_MAX_TOTAL_CHARS", 30_000),
			MaxFiles:      envInt("CONTEXT_MAX_FILES", 8),
			MaxFileKB:     envInt("CONTEXT_MAX_FILE_KB", 512),
			MaxRepoMB:     envInt("CONTEXT_MAX_REPO_MB", 200),
			CacheRows:     envInt("CONTEXT_CACHE_ROWS", 200_000),
			RatioMax:      envFloat("CONTEXT_RATIO_MAX", 0.35),
			MinDiffChars:  envInt("CONTEXT_MIN_DIFF_CHARS", 400),
			Timeout:       envDuration("CONTEXT_TIMEOUT", 20*time.Second),
			Workers:       envInt("CONTEXT_PARSE_WORKERS", 0),
			Languages:     envList("CONTEXT_LANGS"),
			Learnings:     envBoolPtr("CONTEXT_LEARNINGS", true),
			SimHash:       envBoolPtr("CONTEXT_SIMHASH", true),
		}, Research: Research{
			Enabled:    envBool("WEB_RESEARCH", true),
			MaxQueries: envInt("WEB_RESEARCH_MAX_QUERIES", 3),
			Timeout:    envDuration("WEB_RESEARCH_TIMEOUT", 15*time.Second),
			MaxResults: envInt("WEB_RESEARCH_RESULTS", 4),
		},
		Dashboard: Dashboard{
			Enabled:      envBool("DASHBOARD_ENABLED", true),
			Token:        os.Getenv("DASHBOARD_TOKEN"),
			MetricsToken: os.Getenv("METRICS_TOKEN"),
			PublicOrigin: strings.TrimSpace(os.Getenv("PUBLIC_ORIGIN")),
		},
		Store: Store{
			Path:            envString("DB_PATH", "ekravo-review.db"),
			LegacyStateFile: envString("STATE_FILE", ".processed_prs.json"),
		},
		RateLimit: RateLimit{
			Enabled:   envBoolPtr("RATE_LIMIT_ENABLED", true),
			PerMinute: envInt("RATE_LIMIT_PER_MINUTE", DefaultRateLimitPerMinute),
			Burst:     envInt("RATE_LIMIT_BURST", DefaultRateLimitBurst),
		},
		Log: Log{
			Level:  strings.ToUpper(envString("LOG_LEVEL", "INFO")),
			Format: envString("LOG_FORMAT", "text"),
		},
	}

	c.GitHub.PrivateKeyPEM = loadPrivateKey()

	// Keep the poller state next to the database unless the operator picked a
	// path explicitly. The database directory is already writable and backed up
	// with the rest of the bot's state.
	if c.Bot.WatermarkFile == "" && c.Store.Path != "" {
		c.Bot.WatermarkFile = filepath.Join(filepath.Dir(c.Store.Path), "poller-watermark.json")
	}

	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Validate reports configuration problems that would prevent a useful start.
func (c *Config) Validate() error {
	var problems []string

	if c.GitHub.Token == "" && (c.GitHub.AppID == 0 || c.GitHub.PrivateKeyPEM == "") {
		problems = append(problems, "set GITHUB_TOKEN, or GITHUB_APP_ID + GITHUB_APP_PRIVATE_KEY_PATH")
	}
	if len(c.GitHub.Repos) == 0 && c.Bot.WebhookSecret == "" {
		problems = append(problems, "set GITHUB_REPO (owner/repo[,owner/repo2]) or WEBHOOK_SECRET for webhook mode")
	}
	if c.LLM.APIKey == "" && hostedLLM(c.LLM.BaseURL) {
		problems = append(problems, "set LLM_API_KEY (create one at https://ekravo.com)")
	}
	if len(c.LLM.Models) == 0 {
		problems = append(problems, "set LLM_MODELS")
	}
	// The API key is a bearer credential: refuse to start with a base URL that
	// would send it somewhere unapproved instead of failing later on the hot
	// review path. Loopback and the built-in provider list need no extra
	// configuration; anything else must be named in LLM_ALLOWED_HOSTS.
	if strings.TrimSpace(c.LLM.BaseURL) != "" {
		if err := ValidateEndpointURL(c.LLM.BaseURL, EffectiveAllowedHosts(c.LLM.AllowedHosts)); err != nil {
			problems = append(problems, fmt.Sprintf("LLM_BASE_URL is not usable: %v; add the host to LLM_ALLOWED_HOSTS if you trust it", err))
		}
	}
	// The installation token and the App JWT ride on every GitHub request, so
	// GITHUB_API_URL gets the same treatment as LLM_BASE_URL: https is
	// mandatory except for a loopback host.
	if strings.TrimSpace(c.GitHub.BaseURL) != "" {
		if err := ValidateGitHubAPIURL(c.GitHub.BaseURL); err != nil {
			problems = append(problems, fmt.Sprintf("GITHUB_API_URL is not usable: %v", err))
		}
	}
	for _, entry := range c.LLM.AllowedHosts {
		if _, ok := normalizeAllowedHost(entry); !ok {
			problems = append(problems, fmt.Sprintf("LLM_ALLOWED_HOSTS entry %q is not a bare hostname (use \"host.example\" or \"*.example\")", entry))
		}
	}
	if c.Bot.Workers < 1 {
		problems = append(problems, "WORKERS must be at least 1")
	}
	if c.Bot.QueueSize < 1 {
		problems = append(problems, "QUEUE_SIZE must be at least 1")
	}
	switch c.Bot.AutoMergeMethod {
	case "merge", "squash", "rebase":
	default:
		problems = append(problems, "AUTO_MERGE_METHOD must be merge, squash, or rebase")
	}
	if c.LLM.ChunkChars < 2000 {
		problems = append(problems, "LLM_CHUNK_CHARS must be at least 2000")
	}
	// Zero values are allowed: Config literals in tests and embedders predate
	// the context feature and mean "off with defaults".
	switch c.Context.Mode {
	case "", "off", "shadow", "on":
	default:
		problems = append(problems, "CONTEXT_MODE must be off, shadow, or on")
	}
	switch c.Context.Fetch {
	case "", "auto", "tarball", "git", "api":
	default:
		problems = append(problems, "CONTEXT_FETCH must be auto, tarball, git, or api")
	}
	if c.Context.MaxChars != 0 && c.Context.MaxChars < 1000 {
		problems = append(problems, "CONTEXT_MAX_CHARS must be at least 1000")
	}
	if c.Context.RatioMax < 0 || c.Context.RatioMax > 1 {
		problems = append(problems, "CONTEXT_RATIO_MAX must be between 0 and 1")
	}
	if c.Context.Timeout != 0 && c.Context.Timeout < time.Second {
		problems = append(problems, "CONTEXT_TIMEOUT must be at least 1s")
	}
	if c.Research.Enabled && (c.Research.MaxQueries < 1 || c.Research.MaxQueries > 10) {
		problems = append(problems, "WEB_RESEARCH_MAX_QUERIES must be between 1 and 10")
	}
	if len(c.Bot.WebhookSecret) > 0 && len(c.Bot.WebhookSecret) < 16 {
		problems = append(problems, "WEBHOOK_SECRET should be at least 16 characters")
	}
	if c.Dashboard.PublicOrigin != "" {
		if _, err := ParsePublicOrigin(c.Dashboard.PublicOrigin); err != nil {
			problems = append(problems, fmt.Sprintf("PUBLIC_ORIGIN is not usable: %v", err))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// WebhookMode reports whether the bot should serve webhooks instead of polling.
func (c *Config) WebhookMode() bool { return c.Bot.WebhookSecret != "" }

// IsLoopbackAddr reports whether an HTTP listen address binds only to the
// loopback interface. An empty host (":8090", "0.0.0.0:8090", "[::]:8090")
// listens on every interface and is therefore not loopback. Unparseable
// addresses are treated as public so a typo fails closed.
//
// The HTTP server uses this to decide whether an untokened dashboard may be
// served: it can never be exposed beyond the local host without a token.
func IsLoopbackAddr(addr string) bool {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return false
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// Accept a bare host without a port so "localhost" works too.
		host = addr
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// repoNamePattern is the only shape a watch-list entry may take: a GitHub
// owner/repo pair made of characters that cannot alter a URL path.
var repoNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// MaxRepoNameLen bounds a watch-list entry well above GitHub's own limits
// (39-char owners, 100-char repositories).
const MaxRepoNameLen = 140

// ValidRepoName reports whether name is a safe GitHub "owner/repo"
// identifier. Watch-list names come from the dashboard and the stored settings
// row and are interpolated into authenticated GitHub API paths, so anything
// that could change that path -- an extra slash, "..", a query string, a
// fragment, or a control character -- must be rejected before use.
func ValidRepoName(name string) bool {
	if name == "" || name != strings.TrimSpace(name) || len(name) > MaxRepoNameLen {
		return false
	}
	if strings.ContainsAny(name, "?#\\") || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return repoNamePattern.MatchString(name)
}

// Endpoint security
//
// Both the LLM client and the web-research client send a bearer token to the
// configured base URL. A typo, a copied .env, or a hostile dotfile must not be
// able to exfiltrate that credential, so every endpoint is checked before any
// request is made:
//
//   - loopback hosts (127.0.0.1, ::1, localhost) may use http or https, so
//     local OpenAI-compatible servers (Ollama, LM Studio, llama.cpp, vLLM) keep
//     working;
//   - every other host must use https AND be either a well-known provider
//     (ekravo.com, OpenRouter, DeepSeek, Anthropic, Google Gemini, OpenAI, and
//     similar) or a host named in LLM_ALLOWED_HOSTS;
//   - everything else is rejected before a single byte is sent.
//
// LLM_ALLOWED_HOSTS is a comma-separated list of bare hostnames or suffix
// patterns, for example:
//
//	LLM_ALLOWED_HOSTS=llm.corp.example,*.gateway.internal,litellm.example:8443
//
// Schemes, paths, and trailing slashes in entries are ignored; ports are
// ignored because matching is done on the hostname only. A "*.example" entry
// matches subdomains but not the bare domain itself. The variable is only read
// when the AllowedHosts field is empty, so configuration loaded by Load always
// wins.

// knownProviderHosts is the built-in allowlist of credential-safe LLM hosts.
// Keep entries lowercase; exact hosts are matched after normalisation.
var knownProviderHosts = []string{
	"ekravo.com",
	"api.openai.com",
	"api.anthropic.com",
	"openrouter.ai",
	"api.openrouter.ai",
	"generativelanguage.googleapis.com",
	"api.deepseek.com",
	"api.mistral.ai",
	"api.groq.com",
	"api.together.xyz",
	"api.fireworks.ai",
	"api.x.ai",
	"api.cohere.com",
	"api.perplexity.ai",
	"api.cerebras.ai",
	"api.novita.ai",
	"api.deepinfra.com",
	"api.sambanova.ai",
	"api.huggingface.co",
	"router.huggingface.co",
	"api-inference.huggingface.co",
	"api.ollama.com",
	"ollama.com",
	"models.inference.ai.azure.com",
	"dashscope.aliyuncs.com",
	"api.moonshot.cn",
	"open.bigmodel.cn",
	"api.minimax.chat",
	"api.hyperbolic.xyz",
	"api.githubcopilot.com",
}

// knownProviderSuffixes covers regional and per-project hostnames of providers
// already trusted above (Google Vertex AI, Azure OpenAI, and provider-owned
// subdomains).
var knownProviderSuffixes = []string{
	".ekravo.com",
	".openai.com",
	".anthropic.com",
	".openrouter.ai",
	".googleapis.com",
	".deepseek.com",
	".mistral.ai",
	".groq.com",
	".together.xyz",
	".fireworks.ai",
	".x.ai",
	".cohere.com",
	".perplexity.ai",
	".cerebras.ai",
	".novita.ai",
	".deepinfra.com",
	".sambanova.ai",
	".huggingface.co",
	".openai.azure.com",
	".cognitiveservices.azure.com",
	".moonshot.cn",
	".bigmodel.cn",
	".minimax.chat",
	".ollama.com",
	".hyperbolic.xyz",
	".githubcopilot.com",
}

// KnownProviderHosts returns a copy of the built-in provider allowlist. It
// exists so operators (and tests) can see exactly what is trusted by default.
func KnownProviderHosts() []string {
	return append([]string(nil), knownProviderHosts...)
}

// EffectiveAllowedHosts returns the operator allowlist, falling back to
// LLM_ALLOWED_HOSTS when the configured field is empty. Both clients and
// Validate use it so they always agree on what is approved.
func EffectiveAllowedHosts(configured []string) []string {
	if len(configured) > 0 {
		return NormalizeAllowedHosts(configured)
	}
	return AllowedHostsFromEnv()
}

// AllowedHostsFromEnv parses LLM_ALLOWED_HOSTS.
func AllowedHostsFromEnv() []string {
	return NormalizeAllowedHosts(splitList(os.Getenv("LLM_ALLOWED_HOSTS")))
}

// NormalizeAllowedHosts lowercases, strips schemes/paths/ports, and drops
// entries that are not bare hostnames. Duplicates are removed in place.
func NormalizeAllowedHosts(entries []string) []string {
	out := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		host, ok := normalizeAllowedHost(entry)
		if !ok {
			continue
		}
		if _, dup := seen[host]; dup {
			continue
		}
		seen[host] = struct{}{}
		out = append(out, host)
	}
	return out
}

// normalizeAllowedHost turns one allowlist entry into a matchable host pattern.
func normalizeAllowedHost(entry string) (string, bool) {
	h := strings.ToLower(strings.TrimSpace(entry))
	wildcard := false
	if strings.HasPrefix(h, "*.") {
		wildcard = true
		h = h[2:]
	}
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.Trim(h, "[]")
	h = strings.TrimSuffix(h, ".")
	if h == "" || !validHostChars(h) {
		return "", false
	}
	if wildcard {
		return "*." + h, true
	}
	return h, true
}

// validHostChars reports whether h looks like a hostname or IP literal.
func validHostChars(h string) bool {
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.', r == ':', r == '_':
		default:
			return false
		}
	}
	return !strings.HasPrefix(h, ".") && !strings.HasSuffix(h, ".") && !strings.HasPrefix(h, "-")
}

// normalizeHost lowercases a URL hostname and removes IPv6 brackets and a
// trailing root dot.
func normalizeHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.Trim(h, "[]")
	return strings.TrimSuffix(h, ".")
}

// IsLoopbackHost reports whether host is localhost or a loopback IP.
func IsLoopbackHost(host string) bool {
	h := normalizeHost(host)
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// EndpointHostAllowed reports whether host may receive the API key.
func EndpointHostAllowed(host string, extraHosts []string) bool {
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	for _, known := range knownProviderHosts {
		if h == known {
			return true
		}
	}
	for _, suffix := range knownProviderSuffixes {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	for _, entry := range extraHosts {
		if strings.HasPrefix(entry, "*.") {
			suffix := entry[1:] // keep the leading dot
			if strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
				return true
			}
			continue
		}
		if h == entry {
			return true
		}
	}
	return false
}

// ValidateEndpointURL enforces the credential-leak guard rails described
// above. It is shared by the LLM and web-research clients so the two cannot
// drift apart.
func ValidateEndpointURL(rawURL string, extraHosts []string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("base URL is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("base URL %q: %w", trimmed, err)
	}
	switch u.Scheme {
	case "https":
	case "http":
	default:
		return fmt.Errorf("base URL %q: scheme %q is not allowed (want https)", trimmed, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("base URL %q: missing host", trimmed)
	}
	host := normalizeHost(u.Hostname())
	if host == "" {
		return fmt.Errorf("base URL %q: missing host", trimmed)
	}
	if IsLoopbackHost(host) {
		return nil
	}
	if u.Scheme != "https" {
		return fmt.Errorf("base URL %q: remote host %q requires https", trimmed, host)
	}
	if !EndpointHostAllowed(host, extraHosts) {
		return fmt.Errorf("base URL %q: host %q is not an approved provider; add it to LLM_ALLOWED_HOSTS to allow it", trimmed, host)
	}
	return nil
}

// ValidateGitHubAPIURL guards GITHUB_API_URL. The base URL carries the
// installation token and the private-key-signed App JWT on every request, so
// only https is accepted; a loopback host may use http for a local GitHub
// Enterprise or test double. It reuses the ValidateEndpointURL rule shape but
// does not restrict the host, because GitHub Enterprise servers are arbitrary
// operator-chosen hostnames and there is no allowlist.
// ParsePublicOrigin validates the externally visible origin of a deployment
// (PUBLIC_ORIGIN). An origin is scheme plus host and optional port: a path,
// query, fragment, or userinfo would make the CSRF comparison ambiguous, so
// they are rejected instead of silently ignored.
func ParsePublicOrigin(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("origin is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("origin %q: %w", trimmed, err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return nil, fmt.Errorf("origin %q: scheme %q is not allowed (want http or https)", trimmed, u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("origin %q: missing host", trimmed)
	}
	if u.User != nil {
		return nil, fmt.Errorf("origin %q: must not carry credentials", trimmed)
	}
	if p := strings.TrimSuffix(u.Path, "/"); p != "" {
		return nil, fmt.Errorf("origin %q: must not carry a path", trimmed)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("origin %q: must not carry a query or fragment", trimmed)
	}
	return u, nil
}

func ValidateGitHubAPIURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("base URL is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("base URL %q: %w", trimmed, err)
	}
	switch u.Scheme {
	case "https":
	case "http":
	default:
		return fmt.Errorf("base URL %q: scheme %q is not allowed (want https)", trimmed, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("base URL %q: missing host", trimmed)
	}
	host := normalizeHost(u.Hostname())
	if host == "" {
		return fmt.Errorf("base URL %q: missing host", trimmed)
	}
	if IsLoopbackHost(host) {
		return nil
	}
	if u.Scheme != "https" {
		return fmt.Errorf("base URL %q: remote host %q requires https", trimmed, host)
	}
	return nil
}

// GitHubRedirectAllowed reports whether the GitHub client may follow a
// redirect to target. A token-bearing request must never be downgraded to
// cleartext on a non-loopback host.
func GitHubRedirectAllowed(target *url.URL) bool {
	if target == nil {
		return false
	}
	switch target.Scheme {
	case "https":
		return true
	case "http":
		return IsLoopbackHost(target.Hostname())
	default:
		return false
	}
}

// hostedLLM reports whether the endpoint is the managed Ekravo gateway, which
// always needs a key. Local OpenAI-compatible servers (Ollama, LM Studio,
// llama.cpp, vLLM) commonly run without one.
func hostedLLM(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return true
	}
	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	return host == "ekravo.com" || strings.HasSuffix(host, ".ekravo.com")
}

func loadPrivateKey() string {
	if path := os.Getenv("GITHUB_APP_PRIVATE_KEY_PATH"); path != "" {
		if b, err := os.ReadFile(path); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return strings.ReplaceAll(os.Getenv("GITHUB_APP_PRIVATE_KEY"), `\n`, "\n")
}

// loadDotEnv is a deliberately small .env reader: KEY=VALUE lines, optional
// quotes, # comments. Real environment variables always win.
func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		val = strings.Trim(val, `"'`)
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return sc.Err()
}

func setOf(vals []string) map[string]struct{} {
	m := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		if v != "" {
			m[strings.ToLower(v)] = struct{}{}
		}
	}
	return m
}

func envString(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envInt64(key string, def int64) int64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return n
		}
	}
	return def
}

// envBoolPtr is envBool for tri-state settings: the pointer records that the
// operator configured the value, so a zero-value Config keeps the default.
func envBoolPtr(key string, def bool) *bool {
	v := envBool(key, def)
	return &v
}

func envBool(key string, def bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	if n, err := strconv.Atoi(v); err == nil { // bare seconds, legacy style
		return time.Duration(n) * time.Second
	}
	return def
}

func envList(key string) []string {
	return splitList(os.Getenv(key))
}

func envListDefault(key, def string) []string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return splitList(v)
	}
	return splitList(def)
}

func splitList(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
