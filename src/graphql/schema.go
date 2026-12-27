package graphql

import _ "embed"

// Schema is the code-first GraphQL source used to generate schema.graphql.
const Schema = `
	type Joke {
		id: String!
		type: String!
		joke: String
		setup: String
		delivery: String
		categories: [String!]!
	}

	type PaginationMeta {
		totalInDatabase: Int
		totalMatching: Int
		returned: Int
		page: Int
		limit: Int
		limitedToCategories: [String!]
		excludedCategories: [String!]
		query: String
	}

	type JokeList {
		category: String
		jokes: [Joke!]!
		meta: PaginationMeta!
	}

	type CategoryCount {
		category: String!
		count: Int!
	}

	type NamedCount {
		name: String!
		count: Int!
	}

	type CollectionCounts {
		total: Int!
		categories: [NamedCount!]!
	}

	type HomepageBadge {
		label: String!
		status: String!
	}

	type HomepageAction {
		id: String!
		label: String!
		url: String!
		primary: Boolean!
	}

	type HomepageStat {
		id: String!
		label: String!
		value: String!
	}

	type HomepageItem {
		id: String!
		label: String!
		url: String
		description: String!
	}

	type HomepageCommand {
		id: String!
		lang: String!
		command: String!
	}

	type HomepageSection {
		id: String!
		title: String!
		description: String!
		items: [HomepageItem!]!
		commands: [HomepageCommand!]!
		component: String
	}

	type Homepage {
		title: String!
		description: String!
		badge: HomepageBadge
		leadComponent: String
		actions: [HomepageAction!]!
		stats: [HomepageStat!]!
		sections: [HomepageSection!]!
	}

	type APIRootStats { totalJokes: Int! categories: Int! }
	type APIRootEndpoint { key: String! value: String! }
	type APIRoot { message: String! version: String! stats: APIRootStats! endpoints: [APIRootEndpoint!]! }
	type ServerAbout { title: String! content: String! format: String! }
	type ServerDPO { name: String! email: String! privacyUrl: String! }
	type ServerHelpPage { title: String! path: String! }
	type ServerHelp { title: String! content: String! format: String! pages: [ServerHelpPage!]! }
	type ServerMCPAuth { scheme: String! }
	type ServerMCPTool { name: String! description: String! }
	type ServerMCPHelp { enabled: Boolean! url: String! aliases: [String!]! auth: ServerMCPAuth! tools: [ServerMCPTool!]! project: String! }
	type PrivacySummary { dataStoredOnServer: Boolean! dataSold: Boolean! userControl: Boolean! }
	type PrivacyCookie { enabled: Boolean! description: String! }
	type PrivacyCookies { essential: PrivacyCookie! preferences: PrivacyCookie! analytics: PrivacyCookie! }
	type PrivacySharing { condition: String! when: String! data: String! }
	type PrivacyData { sold: Boolean! storedOnServer: Boolean! sharing: [PrivacySharing!]! }
	type PrivacyTracking { enabled: Boolean! type: String! typeName: String! }
	type PrivacyRetention { period: String! exportAvailable: Boolean! deletionAvailable: Boolean! }
	type PrivacyService { name: String! purpose: String! dataSent: String! policyUrl: String! }
	type PrivacyThirdParty { services: [PrivacyService!]! }
	type PrivacyCCPA { applicable: Boolean! optOutUrl: String! userOptedOut: Boolean! }
	type PrivacyContent { consentMessage: String! dataUsage: String! operator: String! format: String! }
	type ServerPrivacy { summary: PrivacySummary! cookies: PrivacyCookies! data: PrivacyData! tracking: PrivacyTracking! retention: PrivacyRetention! thirdParty: PrivacyThirdParty! ccpa: PrivacyCCPA! content: PrivacyContent! }
	type SecurityContact { type: String! value: String! }
	type SecurityPGP { available: Boolean! url: String fingerprint: String }
	type ServerSecurity { contacts: [SecurityContact!]! expires: String! pgp: SecurityPGP! policyUrl: String! thanksUrl: String! reportUrl: String }
	type ServerSecurityPolicy { policy: String! }
	type ServerSecurityThanksEntry { credit: String! date: String! severity: String! }
	type ServerSecurityThanks { entries: [ServerSecurityThanksEntry!]! }
	type ServerTerms { acceptableUse: String! acceptance: String! governingLaw: String! liability: String! }
	type HealthProject { name: String! tagline: String! description: String! }
	type HealthBuild { commit: String! date: String! }
	type HealthCache { fallback: Boolean! }
	type HealthDatabase { fallback: Boolean! }
	type HealthOverlay { enabled: Boolean! running: Boolean! state: String! status: String! hostname: String! }
	type HealthI2P { enabled: Boolean! running: Boolean! state: String! status: String! hostname: String! provider: String! }
	type HealthFeatures { tor: HealthOverlay! i2p: HealthI2P! geoip: String! cache: HealthCache! database: HealthDatabase }
	enum HealthCheckStatus { ok degraded error }
	enum HealthStatus { healthy degraded unhealthy restart_required maintenance shutting_down }
	enum HealthMode { production development debug }
	enum HealthDatabaseType { sqlite libsql postgres mysql mssql }
	enum HealthDatabaseLocality { local remote }
	enum HealthDegradedReason { server_token_invalid secrets_unreadable config_conflict config_migration_failed }
	type HealthCheckEntry { name: String! status: HealthCheckStatus! message: String! }
	type HealthStatEntry { name: String! value: Int64! }
	type Health { project: HealthProject! status: HealthStatus! pendingRestart: Boolean restartReason: [String!] degradedReasons: [HealthDegradedReason!] maintenance: HealthMaintenance version: String! goVersion: String! build: HealthBuild! uptime: String! mode: HealthMode! dbType: HealthDatabaseType! dbLocality: HealthDatabaseLocality! timestamp: String! features: HealthFeatures! checks: [HealthCheckEntry!]! stats: [HealthStatEntry!]! }
	type HealthMaintenance { reason: String! message: String! since: String! selfHealing: HealthSelfHealing! }
	type HealthSelfHealing { enabled: Boolean! exhausted: Boolean! attempts: Int! lastAttempt: String nextAttempt: String }
	scalar Int64

	type Query {
		get: APIRoot!
		apiAutodiscover: Autodiscover!
		homepage: Homepage
		serverAbout: ServerAbout
		serverDpo: ServerDPO
		serverHelp: ServerHelp
		serverHelpMcp: ServerMCPHelp
		serverPrivacy: ServerPrivacy
		serverSecurity: ServerSecurity
		serverSecurityPolicy: ServerSecurityPolicy
		serverSecurityThanks: ServerSecurityThanks
		serverTerms: ServerTerms
		health: Health
		jokesRandom(category: String, limitTo: String, exclude: String, firstName: String, lastName: String): Joke
		jokesRandomText(category: String, limitTo: String, exclude: String, firstName: String, lastName: String): String
		jokesRandomCount(count: Int!, category: String, limitTo: String, exclude: String, firstName: String, lastName: String): [Joke!]
		jokesId(id: String!, firstName: String, lastName: String): Joke
		jokesAll(page: Int, limit: Int, q: String, category: String, limitTo: String, exclude: String, firstName: String, lastName: String): JokeList
		jokesAllText(page: Int, limit: Int, q: String, category: String, limitTo: String, exclude: String, firstName: String, lastName: String): String
		jokesSearch(q: String!, category: String, page: Int, limit: Int): JokeList
		jokesSearchText(q: String!, category: String, page: Int, limit: Int): String
		jokesCategories: [CategoryCount!]!
		jokesCategoriesText: String
		jokesCategoriesCategory(category: String!, page: Int, limit: Int): JokeList
		jokesCount: CollectionCounts!
		jokesCountText: String
	}
	type AutodiscoverAPI { currentVersion: String! }
	type AutodiscoverCLIVersion { key: String! value: CLIBinaryVersion! }
	type CLIBinaryVersion { version: String! sha256: String! }
	type Autodiscover { name: String! version: String! api: AutodiscoverAPI! urls: [String!]! onion: String i2p: String cliVersions: [AutodiscoverCLIVersion!]! cliMinVersion: String }
`

// schemaSnapshot is the committed schema generated from Schema.
//
//go:embed schema.graphql
var schemaSnapshot string
