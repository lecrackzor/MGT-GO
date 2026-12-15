package config

// HTTP Connection Pool Configuration
const (
	HTTPPoolConnections = 128 // Number of connection pools to cache
	HTTPPoolMaxSize     = 128 // Max connections per pool
)

// Database Connection Pool Configuration
const (
	DBConnectionPoolMaxSize    = 20    // Maximum number of connections to keep
	DBConnectionIdleTimeoutSec = 180.0 // Close idle read and write connections after 3 minutes
)

// File Write Batching Configuration
const (
	FileWriteIntervalCollectionSec    = 2.0 // Batch for 2s before flushing
	FileWriteCountThresholdCollection = 5   // Batch up to 5 entries before flushing
)

// SQLite Connection Configuration
const (
	SQLiteConnectionCleanupIntervalSeconds = 5.0 // Run cleanup every 5 seconds
)

// API Configuration
const (
	// APIBaseURL is the host plus the /v2 version prefix. The /hist routes are
	// only served under /v2: without it, POST /hist/{ticker}/{package}/{category}
	// answers 401 for a key that is otherwise valid. The snapshot routes are
	// also served under /v2, so a single versioned base covers every endpoint.
	APIBaseURL = "https://api.gexbot.com/v2"
)

// Archive Recovery Limits
const (
	// DefaultEODMaxLadderMB caps how much ladder data one recovered ticker-day
	// may add. A configured 0 or negative value means "use this default", not
	// "unlimited": unbounded full-ladder recovery is what grew the archive by
	// gigabytes per session. Unlimited is opt-in with a positive override.
	DefaultEODMaxLadderMB = 200

	// DefaultMinFreeGB is the free-space floor applied when the user asks for
	// one. It is 0: the floor is off unless the user turns it on with a positive
	// number of gigabytes, so a new install is never held back by disk space.
	DefaultMinFreeGB = 0

	// DefaultAssumedLimitPerMin is the request ceiling the scheduler assumes
	// when the API sends no X-RateLimit-Limit header. Without it a poll can run
	// all endpoints once a second, unbounded. A configured 0 uses this default.
	DefaultAssumedLimitPerMin = 600

	// DefaultMaxSampleAgeSeconds bounds how old a live sample's vendor timestamp
	// may be when it is fetched. A first poll after the open can receive the
	// vendor's last pre-open snapshot (07:59 ET); at a 1s cadence anything older
	// than a couple of minutes is not "now" and must be rejected, not filed.
	DefaultMaxSampleAgeSeconds = 120
)

// Config Directory and Environment Variables
const (
	// ConfigDirName is the name of the config directory in user's home/config directory
	ConfigDirName = "market-terminal"
	// ConfigFileName is the name of the config file
	ConfigFileName = "config.yaml"
	// APIKeyEnvVar is the environment variable name for the API key
	APIKeyEnvVar = "GEXBOT_API_KEY"
	// NinjaAPIKeyEnvVar fills ninja_api_key only when the settings field is empty.
	NinjaAPIKeyEnvVar = "GEXBOT_NINJA_API_KEY"
	// OldSettingsFileName is the old JSON settings file name (for migration)
	OldSettingsFileName = "market_terminal_settings.json"
)
