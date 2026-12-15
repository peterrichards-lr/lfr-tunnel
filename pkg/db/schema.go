package db

import (
	"strings"
)

// initSchema applies the core tables and runs inline migrations
func (db *DB) initSchema() error {
	schema := `
	CREATE TABLE IF NOT EXISTS users (
		id TEXT PRIMARY KEY,
		email TEXT UNIQUE NOT NULL,
		first_name TEXT,
		last_name TEXT,
		preferred_name TEXT DEFAULT '',
		preferred_domain TEXT DEFAULT '',
		role TEXT NOT NULL DEFAULT 'user',
		status TEXT NOT NULL DEFAULT 'pending',
		approval_token TEXT,
		claim_token TEXT,
		timezone TEXT DEFAULT 'UTC',
		auth_method TEXT DEFAULT 'Magic Link',
		theme_preference TEXT DEFAULT 'system',
		notification_prefs TEXT DEFAULT '{}',
		last_login_at DATETIME,
		last_login_ip TEXT DEFAULT '',
		totp_secret TEXT DEFAULT '',
		totp_enabled INTEGER DEFAULT 0,
		policy_consent_at DATETIME,
		diagnostics_consent_at DATETIME,
		language_preference TEXT NOT NULL DEFAULT 'en',
		subdomain_style TEXT DEFAULT 'liferay',
		rate_limit INTEGER DEFAULT 0,
		max_reservations INTEGER DEFAULT NULL,
		max_custom_domains INTEGER DEFAULT NULL,
		max_active_tunnels INTEGER DEFAULT NULL,
		bandwidth_quota_bytes INTEGER DEFAULT NULL,
		onboarding_status TEXT NOT NULL DEFAULT 'pending',
		onboarding_last_step TEXT DEFAULT '',
		onboarding_reruns INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS subdomain_reservations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id TEXT NOT NULL,
		subdomain TEXT NOT NULL,
		domain TEXT NOT NULL,
		expires_at DATETIME,
		extension_requested INTEGER DEFAULT 0,
		passcode TEXT DEFAULT '',
		whitelist_ips TEXT DEFAULT '',
		access_mode TEXT DEFAULT 'or',
		scan_request_bodies INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_subdomain_domain ON subdomain_reservations(subdomain, domain);

	CREATE TABLE IF NOT EXISTS subdomain_acl (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		subdomain TEXT NOT NULL,
		domain TEXT NOT NULL,
		identity TEXT NOT NULL,
		name TEXT DEFAULT '',
		email TEXT DEFAULT '',
		expires_at DATETIME,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_subdomain_domain_identity ON subdomain_acl(subdomain, domain, identity);


	CREATE TABLE IF NOT EXISTS personal_access_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id TEXT NOT NULL,
		token_hash TEXT UNIQUE NOT NULL,
		token_prefix TEXT NOT NULL,
		name TEXT NOT NULL,
		expires_at DATETIME,
		revoked_at DATETIME,
		last_used_at DATETIME,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		-- '' | pending | granted | denied -- see the PATPermanence* constants (#2267).
		permanence_state TEXT NOT NULL DEFAULT '',
		-- 1 once the holder has been warned this token is about to expire (#2344).
		expiry_warning_sent INTEGER NOT NULL DEFAULT 0,
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS tunnel_audit_logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id TEXT NOT NULL,
		subdomain_prefix TEXT NOT NULL,
		ports TEXT NOT NULL,
		remote_ip TEXT NOT NULL,
		connected_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		disconnected_at DATETIME,
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE SET NULL
	);

	
	CREATE TABLE IF NOT EXISTS admin_magic_links (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		email TEXT NOT NULL,
		token_hash TEXT NOT NULL UNIQUE,
		client_ip TEXT NOT NULL,
		created_at DATETIME NOT NULL DEFAULT (datetime('now')),
		expires_at DATETIME NOT NULL,
		used_at DATETIME
	);
	CREATE INDEX IF NOT EXISTS idx_magic_email ON admin_magic_links(email);
	-- Portal sessions were held only in memory, so every restart -- including a routine
	-- deploy -- signed out every logged-in user (#1304). Stored as a hash of the cookie
	-- value, never the value itself, on the same reasoning as personal_access_tokens: the
	-- row is then useless to anyone who reads the database.
	CREATE TABLE IF NOT EXISTS portal_sessions (
		token_hash TEXT PRIMARY KEY,
		email TEXT NOT NULL,
		client_ip TEXT,
		view_as_role TEXT,
		previous_login_at DATETIME,
		killed_previous_session INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT (datetime('now')),
		expires_at DATETIME NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_portal_sessions_email ON portal_sessions(email);
	CREATE INDEX IF NOT EXISTS idx_portal_sessions_expiry ON portal_sessions(expires_at);
	CREATE TABLE IF NOT EXISTS admin_audit_log (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		actor_id   TEXT    NOT NULL,
		action     TEXT    NOT NULL,
		target_type TEXT   NOT NULL,
		target_id  TEXT    NOT NULL,
		details    TEXT,
		ip_address TEXT,
		created_at DATETIME NOT NULL DEFAULT (datetime('now'))
	);

	CREATE INDEX IF NOT EXISTS idx_audit_actor  ON admin_audit_log(actor_id);
	CREATE INDEX IF NOT EXISTS idx_audit_action ON admin_audit_log(action);
	CREATE INDEX IF NOT EXISTS idx_audit_target ON admin_audit_log(target_id);

	CREATE TABLE IF NOT EXISTS ip_blacklist (
		ip_address TEXT PRIMARY KEY,
		reason TEXT,
		banned_by TEXT,
		banned_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		-- NULL means the ban never expires, which is what a manual ban by an admin is.
		-- Automatic bans carry a real expiry (#1353).
		expires_at DATETIME,
		-- How many times this address has been auto-banned. Survives expiry, because
		-- escalation would otherwise reset every time a ban lapsed.
		ban_count INTEGER NOT NULL DEFAULT 0
	);

	CREATE TABLE IF NOT EXISTS tunnel_metrics (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id TEXT NOT NULL,
		subdomain_prefix TEXT NOT NULL,
		full_host TEXT NOT NULL,
		bytes_in INTEGER NOT NULL,
		bytes_out INTEGER NOT NULL,
		connected_at DATETIME NOT NULL,
		recorded_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		node_id TEXT DEFAULT 'control'
	);

	-- How each user's client chose its gateway: one row per user per day per SOURCE (#1922,
	-- #2372).
	--
	-- Per DAY, not per session, for the same reason region_probes is: this answers questions
	-- about people, and a user who reconnects fifty times must not outweigh one who connects
	-- once. Per SOURCE as well since #2372: keyed on (user, day) alone, the last registration of
	-- the day overwrote the others, so a failover or failback -- transient by nature, and nearly
	-- always followed by another registration -- was erased by the very reconnect that ended it.
	-- In production, of the two failbacks registered directly on central, one was overwritten.
	--
	-- A pinned client runs no latency probe, so it already sends an empty probe set --
	-- indistinguishable from a client with reporting off or one too old to send any. This
	-- table is what tells those apart.
	CREATE TABLE IF NOT EXISTS client_region_source (
		user_id TEXT NOT NULL,
		day TEXT NOT NULL,
		source TEXT NOT NULL,
		recorded_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (user_id, day, source)
	);

	-- One row per user per region per day (#1151). The day is part of the key on purpose: a
	-- user who reconnects fifty times overwrites the same row rather than adding fifty samples,
	-- so the distribution counts PEOPLE rather than sessions. Counting sessions is the trap the
	-- country panel fell into, where one heavy user dominated the figures.
	--
	-- No IP and no derived location. An RTT is not personal data in the way either of those is,
	-- which is what makes this answerable at all.
	CREATE TABLE IF NOT EXISTS region_probes (
		user_id TEXT NOT NULL,
		region TEXT NOT NULL,
		day TEXT NOT NULL,
		rtt_ms INTEGER,
		recorded_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (user_id, region, day)
	);

	-- Collected diagnostic log bundles (#1894). The first user data this gateway stores on the
	-- owner's behalf; #1696 created no store deliberately so that this would be a decision.
	--
	-- ON DELETE CASCADE is the load-bearing part: a GDPR erasure cannot leave a bundle behind,
	-- and it cannot be forgotten the way a second deletion path in Go could be. The content is
	-- the redacted, bounded bundle from #1885 -- application request and response bodies never
	-- travel, so this is log metadata rather than customer traffic.
	CREATE TABLE IF NOT EXISTS diagnostics_bundles (
		id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		requested_by TEXT NOT NULL,
		kind TEXT NOT NULL,
		content BLOB NOT NULL,
		bytes INTEGER NOT NULL,
		truncated INTEGER NOT NULL DEFAULT 0,
		dropped_lines INTEGER NOT NULL DEFAULT 0,
		collected_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
	);

	CREATE INDEX IF NOT EXISTS idx_diagnostics_bundles_user ON diagnostics_bundles(user_id, collected_at);

	CREATE TABLE IF NOT EXISTS admin_settings (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS gateway_runs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		start_time DATETIME NOT NULL,
		end_time DATETIME
	);

	CREATE TABLE IF NOT EXISTS guest_invitations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		subdomain TEXT NOT NULL,
		domain TEXT NOT NULL,
		name TEXT NOT NULL,
		email TEXT NOT NULL,
		expires_at DATETIME NOT NULL,
		created_by TEXT NOT NULL,
		claimed_at DATETIME,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	`

	_, err := db.conn.Exec(schema)
	if err != nil {
		return err
	}

	// Create schema_version table if not exists
	_, err = db.conn.Exec(`
		CREATE TABLE IF NOT EXISTS schema_version (
			version INTEGER PRIMARY KEY,
			applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
	`)
	if err != nil {
		return err
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback() //nolint:errcheck
	}()

	var currentVersion int
	err = tx.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_version").Scan(&currentVersion)
	if err != nil {
		return err
	}

	for _, m := range migrations {
		if m.version <= currentVersion {
			continue
		}

		_, err := tx.Exec(m.query)
		if err != nil {
			// If column or table already exists (e.g. legacy DB that had columns added ad-hoc),
			// we skip error but still record the version to prevent future attempts.
			errStr := strings.ToLower(err.Error())
			if !strings.Contains(errStr, "duplicate column name") && !strings.Contains(errStr, "already exists") {
				return err
			}
		}

		_, err = tx.Exec("INSERT INTO schema_version (version) VALUES (?)", m.version)
		if err != nil {
			return err
		}
	}

	return tx.Commit()
}

type migration struct {
	version int
	query   string
}

var migrations = []migration{
	{1, "ALTER TABLE users ADD COLUMN verification_token TEXT"},
	{2, "ALTER TABLE users ADD COLUMN last_client_version TEXT"},
	{3, "ALTER TABLE users ADD COLUMN last_client_os TEXT"},
	{4, "ALTER TABLE users ADD COLUMN rate_limit INTEGER DEFAULT 0"},
	{5, "ALTER TABLE users ADD COLUMN max_reservations INTEGER DEFAULT NULL"},
	{6, "ALTER TABLE users ADD COLUMN max_active_tunnels INTEGER DEFAULT NULL"},
	{7, "ALTER TABLE subdomain_reservations ADD COLUMN extension_requested INTEGER DEFAULT 0"},
	{8, "ALTER TABLE subdomain_reservations ADD COLUMN passcode TEXT DEFAULT ''"},
	{9, "ALTER TABLE subdomain_reservations ADD COLUMN whitelist_ips TEXT DEFAULT ''"},
	{10, "ALTER TABLE subdomain_reservations ADD COLUMN access_mode TEXT DEFAULT 'or'"},
	{11, "ALTER TABLE subdomain_reservations ADD COLUMN expiry_warning_sent INTEGER DEFAULT 0"},
	{12, "ALTER TABLE tunnel_metrics ADD COLUMN node_id TEXT DEFAULT 'control'"},
	{13, "ALTER TABLE users ADD COLUMN onboarding_status TEXT NOT NULL DEFAULT 'pending'"},
	{14, "ALTER TABLE users ADD COLUMN onboarding_last_step TEXT DEFAULT ''"},
	{15, "ALTER TABLE users ADD COLUMN onboarding_reruns INTEGER NOT NULL DEFAULT 0"},
	{16, "CREATE TABLE IF NOT EXISTS webhook_queue (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL, description TEXT NOT NULL, color TEXT NOT NULL, facts TEXT NOT NULL, created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)"},
	{17, "ALTER TABLE users ADD COLUMN preferred_domain TEXT DEFAULT ''"},
	{18, "ALTER TABLE users ADD COLUMN subdomain_style TEXT DEFAULT 'liferay'"},
	{19, "CREATE TABLE IF NOT EXISTS vanity_domain_status (full_host TEXT PRIMARY KEY, user_id TEXT NOT NULL DEFAULT '', requested_at DATETIME, nginx_config_at DATETIME, cert_issued_at DATETIME, live_at DATETIME, failed_stage TEXT, error_message TEXT, updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)"},
	// #1004 added db.User.MaxCustomDomains (the per-user override for the new, separate
	// custom-domain quota) but this migration was missed initially -- without it, the column
	// never existed on an already-provisioned DB, so every read/write of that field silently
	// no-op'd: the admin "Max Custom Domains" field appeared to save (200 OK) but the value
	// was never actually persisted or read back.
	{20, "ALTER TABLE users ADD COLUMN max_custom_domains INTEGER DEFAULT NULL"},
	// Custom domain reservations (subdomain = '') are now always permanent (#1009) -- the
	// expiry+quarantine+extension model exists to reclaim a shared, contested namespace, which
	// doesn't apply to a domain nobody but its owner can ever claim. Backfills any row created
	// before this fix that got a real expiry date from the previous role-based logic.
	{21, "UPDATE subdomain_reservations SET expires_at = NULL WHERE subdomain = ''"},
	// Automatic rate-limit bans used to be permanent, with no in-band way to undo one -- the
	// blacklist check runs before all routing, so a banned address cannot reach the admin API
	// to unban itself (#1353). NULL keeps the existing rows permanent, which is right: they
	// were all placed under the old behaviour, and an operator may have meant them.
	{22, "ALTER TABLE ip_blacklist ADD COLUMN expires_at DATETIME"},
	{23, "ALTER TABLE ip_blacklist ADD COLUMN ban_count INTEGER NOT NULL DEFAULT 0"},
	// Region probe results, reported by the client at registration (#1151). The client already
	// measured RTT to every advertised region to pick one, then threw the rest away -- and
	// those numbers are the best available answer to "do we need an edge here", better than
	// geography, because they include the VPN, tethering and routing penalties a country code
	// cannot show.
	{24, "CREATE TABLE IF NOT EXISTS region_probes (user_id TEXT NOT NULL, region TEXT NOT NULL, day TEXT NOT NULL, rtt_ms INTEGER, recorded_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, PRIMARY KEY (user_id, region, day))"},

	// Anonymous geographic distribution (#1152). The absence of a user column is the
	// feature: a client IP is resolved to a country in memory at registration and then
	// discarded, and only the number of distinct users per bucket per ISO week is
	// written. With no identifier in the row there is nothing to re-link, which is what
	// makes this anonymous rather than pseudonymous -- so this table must never gain a
	// column capable of holding a user and a location together.
	//
	// 25, not 24: #1151 landed on 24 while this branch was parked, and two migrations
	// sharing a version means whichever runs second is skipped on every database that
	// already recorded that version -- a table that silently never exists in production
	// while every fresh test database has it.
	{25, `CREATE TABLE IF NOT EXISTS location_stats (
		period TEXT NOT NULL,
		bucket TEXT NOT NULL,
		count INTEGER NOT NULL,
		updated_at DATETIME NOT NULL DEFAULT (datetime('now')),
		PRIMARY KEY (period, bucket)
	)`},

	// The session cookie's SameSite mode, recorded per session (#1655).
	//
	// Browsers send a cookie's value back and none of its attributes, so a server re-issuing a
	// cookie -- which sliding expiry requires -- cannot know how the original was configured.
	// The three login paths do not agree (admin magic-link uses Strict, portal and SSO use Lax,
	// see #1661), so guessing would silently downgrade the most privileged of the three.
	//
	// Stored rather than derived, and persisted rather than kept in memory only: a session
	// surviving a restart (#1304) must be re-issued with the mode it was created with, not
	// whatever the default happens to be.
	//
	// Empty means "created before this column existed" -- see sameSiteFromStored, which leaves
	// such a session's cookie alone rather than re-issuing it with a guess.
	{26, "ALTER TABLE portal_sessions ADD COLUMN same_site TEXT NOT NULL DEFAULT ''"},

	// The append-only consent history behind versioned re-consent (#1707).
	//
	// Append-only is the whole point. `users.policy_consent_at` was stamped once at
	// registration and then overwritten by nothing, because nothing ever asked again;
	// the moment a document can change, a single timestamp stops being able to say
	// WHICH text was agreed to. There is deliberately no UNIQUE constraint on
	// (user_id, document_id, version) -- re-accepting the same version is a real event
	// with its own time, and deduplicating it here would throw that away.
	//
	// ip and user_agent are captured because a consent record that cannot say where the
	// acceptance came from is materially weaker as evidence than one that can.
	{27, `CREATE TABLE IF NOT EXISTS user_acknowledgements (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id TEXT NOT NULL,
		document_id TEXT NOT NULL,
		version TEXT NOT NULL,
		accepted_at DATETIME NOT NULL,
		ip TEXT DEFAULT '',
		user_agent TEXT DEFAULT '',
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
	)`},
	{28, "CREATE INDEX IF NOT EXISTS idx_user_ack_lookup ON user_acknowledgements(user_id, document_id, version)"},

	// When each user first had a given document version put in front of them, which is
	// what the grace window is measured from (#1707).
	//
	// Separate from user_acknowledgements rather than a column on it: a notice exists
	// for people who have NOT accepted -- that is the entire population the deadline
	// applies to -- so it cannot live on an acceptance row. Keeping it apart also keeps
	// the mutable warning_sent_at out of the acceptance table, so "append-only" stays
	// true of the table carrying the audit trail.
	{29, `CREATE TABLE IF NOT EXISTS user_acknowledgement_notices (
		user_id TEXT NOT NULL,
		document_id TEXT NOT NULL,
		version TEXT NOT NULL,
		first_seen_at DATETIME NOT NULL,
		warning_sent_at DATETIME,
		PRIMARY KEY (user_id, document_id, version),
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
	)`},

	// Whether this user has agreed to an administrator collecting their client's
	// diagnostic logs (#1696).
	//
	// Nullable with no default, and deliberately NOT backfilled from anything: every
	// account that exists when this migration runs has never been asked the question,
	// and a column defaulted to "on" would record consent nobody gave. NULL is off.
	{30, "ALTER TABLE users ADD COLUMN diagnostics_consent_at DATETIME"},

	// Collected diagnostic log bundles (#1894, part 3b of #1763).
	//
	// The first user data this gateway stores on the owner's behalf. #1696 deliberately created
	// no store so that this would be a decision rather than a side effect, and the decisions are
	// recorded here because the schema is where they become real:
	//
	//   * ON DELETE CASCADE, so a GDPR erasure cannot leave a bundle behind. The alternative --
	//     remembering to delete it in api.go -- is the kind of thing that is right until someone
	//     adds a second deletion path.
	//   * requested_by is kept because an uploaded bundle without the admin who asked for it is
	//     evidence of a collection nobody can account for.
	//   * content is the redacted, bounded bundle from #1885. Application request and response
	//     bodies never travel, so this is log metadata, not customer traffic.
	{31, `CREATE TABLE IF NOT EXISTS diagnostics_bundles (
		id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		requested_by TEXT NOT NULL,
		kind TEXT NOT NULL,
		content BLOB NOT NULL,
		bytes INTEGER NOT NULL,
		truncated INTEGER NOT NULL DEFAULT 0,
		dropped_lines INTEGER NOT NULL DEFAULT 0,
		collected_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
	)`},
	{32, "CREATE INDEX IF NOT EXISTS idx_diagnostics_bundles_user ON diagnostics_bundles(user_id, collected_at)"},

	// Normalise acknowledgement timestamps written before #1897.
	//
	// Rows recorded by the old write path hold Go's time.Time.String() form --
	// "2026-09-12 05:15:12.509239608 +0000 UTC" -- which SQLite cannot parse, so every date
	// function over the column returned NULL. The first 19 characters are already exactly the
	// format SQLite wants, so the repair is a truncation rather than a reparse.
	//
	// Guarded three ways so it cannot touch a row it should not: only rows longer than 19
	// characters, only those whose first 19 look like a datetime, and only those carrying the
	// timezone suffix that identifies the Go format. A correctly-written row is already 19
	// characters and matches none of them.
	{33, `UPDATE user_acknowledgements
	      SET accepted_at = substr(accepted_at, 1, 19)
	      WHERE length(accepted_at) > 19
	        AND accepted_at LIKE '____-__-__ __:__:__%'
	        AND accepted_at LIKE '%UTC%'`},
	{34, `CREATE TABLE IF NOT EXISTS client_region_source (
		user_id TEXT NOT NULL,
		day TEXT NOT NULL,
		source TEXT NOT NULL,
		recorded_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (user_id, day)
	)`},

	// The per-user bandwidth allowance (#1959).
	//
	// NULL, deliberately, and never backfilled. NULL means "this user has no override", not
	// "this user is unlimited" -- resolution falls through to the role setting and then to
	// the global default, the same three-level shape max_reservations has had since #1004.
	// Backfilling the global default into the column would freeze today's number onto every
	// existing account, so a later change to the fleet default would silently apply to new
	// users only. That is the #1004 failure in reverse: there, a missing migration made the
	// column never exist and every write silently no-op; here, an over-eager one would make
	// every row opt out of the setting it is supposed to inherit.
	{35, "ALTER TABLE users ADD COLUMN bandwidth_quota_bytes INTEGER DEFAULT NULL"},
	// Where a request to make a Personal Access Token never expire has got to (#2267), for
	// gateways whose never_expires.tokens policy is "approval".
	//
	// Defaults to '' -- PATPermanenceNone -- on every existing row, which is the honest
	// backfill: none of those holders asked for anything, and marking them 'granted' because
	// they happen to be permanent would invent an approval nobody gave. A token that is
	// already permanent stays permanent either way; #2264's rule is that a policy governs new
	// grants and never reaches back.
	{36, "ALTER TABLE personal_access_tokens ADD COLUMN permanence_state TEXT NOT NULL DEFAULT ''"},
	// Whether a token's holder has been warned it is about to expire (#2344). The same
	// once-only stage as subdomain_reservations.expiry_warning_sent, so an hourly sweep sends
	// one email, not one an hour. 0 on every existing row: none of them has been warned, and
	// the sweep only ever selects tokens inside the warning window, so this does not send
	// anything to a token with weeks left.
	{37, "ALTER TABLE personal_access_tokens ADD COLUMN expiry_warning_sent INTEGER NOT NULL DEFAULT 0"},
	// Re-key client_region_source from (user_id, day) to (user_id, day, source) (#2372). SQLite
	// cannot alter a primary key, so the table is rebuilt: clear any stale copy, copy the rows out,
	// drop, recreate with the new key, copy back, drop the copy.
	//
	// Shaped by two constraints. Single-statement entries, because nothing else here relies on
	// the driver executing several statements in one Exec, and this is not the change to find
	// out on. And the LATEST entry must be safe to re-run: TestSchemaMigrationVersioning deletes
	// the newest schema_version row and re-runs initSchema, and a draft that ended on
	// `ALTER TABLE ... RENAME` failed there with "no such table" -- which in production is a
	// gateway that will not start. Ending on DROP TABLE IF EXISTS, with the copy-back as INSERT
	// OR IGNORE, makes a re-run harmless. All migrations run in one transaction, so a failure
	// part-way rolls the whole rebuild back rather than leaving the rows in the copy.
	//
	// Safe on both histories: on an existing database every row comes back (the old key is a
	// subset of the new one, so none can collide); on a fresh one the base schema already
	// created the new shape and the rebuild moves nothing.
	// A stale copy left by some earlier hand-run would make 39's CREATE ... IF NOT EXISTS a no-op,
	// so the live rows would never be copied out and 40 would drop them (#2374 review, reproduced
	// by hand). The live table is the truth; clear any leftover first.
	{38, "DROP TABLE IF EXISTS client_region_source_pre2372"},
	{39, `CREATE TABLE IF NOT EXISTS client_region_source_pre2372 AS
		SELECT user_id, day, source, recorded_at FROM client_region_source`},
	{40, "DROP TABLE IF EXISTS client_region_source"},
	{41, `CREATE TABLE IF NOT EXISTS client_region_source (
		user_id TEXT NOT NULL,
		day TEXT NOT NULL,
		source TEXT NOT NULL,
		recorded_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (user_id, day, source)
	)`},
	{42, `INSERT OR IGNORE INTO client_region_source (user_id, day, source, recorded_at)
		SELECT user_id, day, source, recorded_at FROM client_region_source_pre2372`},
	{43, "DROP TABLE IF EXISTS client_region_source_pre2372"},
	// Which SSO provider created a portal session, "" for any other sign-in (#2482). force_mfa
	// is satisfied per session by a provider configured with satisfies_mfa, so the session --
	// not the account -- has to remember how it signed in, across a restart as well.
	{44, "ALTER TABLE portal_sessions ADD COLUMN auth_provider TEXT NOT NULL DEFAULT ''"},
	// An account whose mailbox the gateway has confirmed itself, for an SSO provider configured
	// with email_verification: gateway (#2472). Cascades with the user, as a GDPR erasure must.
	{45, `CREATE TABLE IF NOT EXISTS user_email_confirmations (
		user_id TEXT PRIMARY KEY,
		confirmed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		method TEXT NOT NULL,
		FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
	)`},
	// Whether the session's sign-in carried the account's names from its identity provider, so
	// they are shown read-only for it (#2515). Session-scoped like auth_provider (migration 44).
	{46, "ALTER TABLE portal_sessions ADD COLUMN names_from_provider INTEGER NOT NULL DEFAULT 0"},
	// Per-tunnel opt-in to the WAF's request-body rules (#2691), off by default because those
	// rules refuse ordinary content (#2688).
	{47, "ALTER TABLE subdomain_reservations ADD COLUMN scan_request_bodies INTEGER NOT NULL DEFAULT 0"},
}
