#!/usr/bin/env bash
# Runs the setup Job script and mysql-setup.sql against mysql:8.4 and
# mysql:8.0 in docker and checks the users they create, mark and grant, and
# the passwords they set.
# Usage: bash hack/test-mysql-setup.sh
# Scenario functions are called through scenario().
# shellcheck disable=SC2317,SC2329
set -euo pipefail
cd "$(dirname "$0")/.."

name="tsuga-mysql-setup-test-$$"
work="$(mktemp -d)"
cleanup() {
	docker rm -fv "$name" >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

MYSQL_SETUP_SCRIPT_OUT="$work/setup.sh" go test ./internal/collection/ -run '^TestDumpMySQLSetupScript$' -count=1 >/dev/null
[[ -s "$work/setup.sh" ]] || {
	echo "setup script not dumped" >&2
	exit 1
}

# start_server IMAGE [SERVER_ARGS...]: replaces the test container and waits
# until it accepts TCP connections.
start_server() {
	local image="$1"
	shift
	docker rm -fv "$name" >/dev/null 2>&1 || true
	docker run -d --name "$name" -e MYSQL_ROOT_PASSWORD=admin "$image" "$@" >/dev/null
	docker exec "$name" sh -c 'mkdir -p /scripts /work && chown 999 /work'
	docker cp internal/collection/assets/mysql-setup.sql "$name:/scripts/mysql-setup.sql" >/dev/null
	docker cp "$work/setup.sh" "$name:/setup.sh" >/dev/null
	docker exec "$name" chmod 644 /setup.sh /scripts/mysql-setup.sql
	for _ in $(seq 90); do
		docker exec -e MYSQL_PWD=admin "$name" mysqladmin -uroot -h127.0.0.1 ping >/dev/null 2>&1 && return 0
		sleep 2
	done
	echo "$image did not start" >&2
	return 1
}

admin_sql() {
	docker exec -e MYSQL_PWD=admin "$name" mysql -uroot -h127.0.0.1 -N -B -e "$1"
}

reset_user() {
	admin_sql "DROP USER IF EXISTS '$1'@'%', '$1'@'10.0.%'"
}

# as_user USER PASSWORD SQL: runs SQL as USER over TLS.
as_user() {
	docker exec -e MYSQL_PWD="$2" "$name" mysql -u "$1" -h127.0.0.1 --ssl-mode=REQUIRED -N -B -e "$3"
}

expect_login() {
	if ! as_user "$1" "$2" 'SELECT 1' >/dev/null 2>&1; then
		echo "  $1 cannot log in with password $2" >&2
		return 1
	fi
}

expect_no_login() {
	if as_user "$1" "$2" 'SELECT 1' >/dev/null 2>&1; then
		echo "  $1 can log in with password $2" >&2
		return 1
	fi
}

# expect_marked USER 1|0
expect_marked() {
	local got
	got="$(admin_sql "SELECT COUNT(*) FROM information_schema.USER_ATTRIBUTES WHERE USER = '$1' AND HOST = '%' AND JSON_UNQUOTE(JSON_EXTRACT(ATTRIBUTE, '\$.\"managed-by\"')) = 'tsuga-operator'")"
	if [[ "$got" != "$2" ]]; then
		echo "  $1 marked = $got, want $2" >&2
		return 1
	fi
}

grants() {
	admin_sql "SHOW GRANTS FOR '$1'@'%'"
}

expect_monitor_grants() {
	local got want
	got="$(grants "$1")"
	want="GRANT PROCESS, REPLICATION CLIENT ON *.* TO \`$1\`@\`%\`
GRANT SELECT ON \`performance_schema\`.* TO \`$1\`@\`%\`"
	if [[ "$got" != "$want" ]]; then
		printf '  grants for %s:\n%s\n  want:\n%s\n' "$1" "$got" "$want" >&2
		return 1
	fi
}

expect_no_grants() {
	local got
	got="$(grants "$1")"
	if [[ "$got" != "GRANT USAGE ON *.* TO \`$1\`@\`%\`" ]]; then
		printf '  %s has grants:\n%s\n' "$1" "$got" >&2
		return 1
	fi
}

auth_string() {
	admin_sql "SELECT HEX(authentication_string) FROM mysql.user WHERE User = '$1' AND Host = '%'"
}

# run_setup USER PASSWORD: runs the Job script as the Job would (UID 999, env
# only), output in $work/out, exit code in $setup_rc.
run_setup() {
	set +e
	docker exec -u 999 \
		-e DB_HOST=127.0.0.1 -e DB_PORT=3306 -e SSL_MODE=REQUIRED \
		-e ADMIN_USER="${SETUP_ADMIN:-root}" -e ADMIN_PASSWORD="${SETUP_ADMIN_PASSWORD:-admin}" -e ADMIN_SECRET=orders-mysql-admin \
		-e MONITOR_SECRET=orders-db-mysql-monitor \
		-e MONITOR_USER="$1" -e OTEL_MONITOR_PASSWORD="$2" \
		"$name" sh /setup.sh >"$work/out" 2>&1
	setup_rc=$?
	set -e
}

# expect_rc 0|nonzero
expect_rc() {
	if [[ "$1" == nonzero && "$setup_rc" != 0 ]] || [[ "$1" == "$setup_rc" ]]; then
		return 0
	fi
	echo "  setup exited $setup_rc, want $1. Output:" >&2
	sed 's/^/    /' "$work/out" >&2
	return 1
}

expect_output() {
	if ! grep -qF -- "$1" "$work/out"; then
		echo "  output lacks: $1. Output:" >&2
		sed 's/^/    /' "$work/out" >&2
		return 1
	fi
}

failed=0
scenario() {
	local desc="$1"
	shift
	set +e
	(
		set -e
		"$@"
	)
	local rc=$?
	set -e
	if [[ $rc -eq 0 ]]; then
		echo "ok   $image: $desc"
	else
		echo "FAIL $image: $desc"
		failed=1
	fi
}

fresh() {
	reset_user otel_monitor
	admin_sql "CREATE DATABASE IF NOT EXISTS app; CREATE TABLE IF NOT EXISTS app.t (id INT)"
	run_setup otel_monitor pw-one
	expect_rc 0
	expect_marked otel_monitor 1
	expect_monitor_grants otel_monitor
	as_user otel_monitor pw-one 'SELECT COUNT(*) FROM performance_schema.events_statements_summary_by_digest' >/dev/null
	if as_user otel_monitor pw-one 'SELECT * FROM app.t' >/dev/null 2>&1; then
		echo "  otel_monitor can read app.t" >&2
		return 1
	fi
}

rerun() {
	local before
	before="$(grants otel_monitor)"
	run_setup otel_monitor pw-one
	expect_rc 0
	[[ "$(grants otel_monitor)" == "$before" ]] || {
		echo "  grants differ after the second run" >&2
		return 1
	}
	expect_login otel_monitor pw-one
}

rotate() {
	run_setup otel_monitor pw-two
	expect_rc 0
	expect_login otel_monitor pw-two
	expect_no_login otel_monitor pw-one
}

foreign_unmarked_match() {
	reset_user dba_mon
	admin_sql "CREATE USER 'dba_mon'@'%' IDENTIFIED BY 'pw-x'"
	local before
	before="$(auth_string dba_mon)"
	run_setup dba_mon pw-x
	expect_rc 0
	expect_marked dba_mon 0
	expect_monitor_grants dba_mon
	[[ "$(auth_string dba_mon)" == "$before" ]] || {
		echo "  dba_mon password was reset" >&2
		return 1
	}
	expect_login dba_mon pw-x
}

foreign_unmarked_mismatch() {
	reset_user dba_mon
	admin_sql "CREATE USER 'dba_mon'@'%' IDENTIFIED BY 'pw-x'"
	run_setup dba_mon pw-y
	expect_rc nonzero
	expect_output 'user dba_mon exists, is not managed by tsuga-operator, and the password in the Secret does not match'
	expect_marked dba_mon 0
	expect_no_grants dba_mon
	expect_login dba_mon pw-x
}

foreign_host() {
	reset_user otel_monitor
	admin_sql "CREATE USER 'otel_monitor'@'10.0.%' IDENTIFIED BY 'pw-h'"
	run_setup otel_monitor pw-one
	reset_user otel_monitor
	expect_rc nonzero
	expect_output "user otel_monitor also exists for host '10.0.%': MySQL would authenticate the collector as that account; drop it or choose another spec.role"
}

# least_privilege_admin: an admin with only the privileges the API documents
# (CREATE USER, and PROCESS, REPLICATION CLIENT and SELECT on
# performance_schema to grant) provisions and still detects a foreign host.
least_privilege_admin() {
	admin_sql "DROP USER IF EXISTS 'dba'@'%'; CREATE USER 'dba'@'%' IDENTIFIED BY 'dba-pw'; GRANT CREATE USER, PROCESS, REPLICATION CLIENT ON *.* TO 'dba'@'%' WITH GRANT OPTION; GRANT SELECT ON performance_schema.* TO 'dba'@'%' WITH GRANT OPTION"
	reset_user otel_monitor
	SETUP_ADMIN=dba SETUP_ADMIN_PASSWORD=dba-pw run_setup otel_monitor pw-one
	expect_rc 0
	expect_marked otel_monitor 1
	expect_monitor_grants otel_monitor
	reset_user otel_monitor
	admin_sql "CREATE USER 'otel_monitor'@'10.0.%' IDENTIFIED BY 'pw-h'"
	SETUP_ADMIN=dba SETUP_ADMIN_PASSWORD=dba-pw run_setup otel_monitor pw-one
	reset_user otel_monitor
	admin_sql "DROP USER 'dba'@'%'"
	expect_rc nonzero
	expect_output "user otel_monitor also exists for host '10.0.%': MySQL would authenticate the collector as that account; drop it or choose another spec.role"
}

# hidden_system_user: an account at a more specific host that holds
# SYSTEM_USER is invisible to an admin without it, so only the login shows it.
hidden_system_user() {
	admin_sql "DROP USER IF EXISTS 'dba'@'%'; CREATE USER 'dba'@'%' IDENTIFIED BY 'dba-pw'; GRANT CREATE USER, PROCESS, REPLICATION CLIENT ON *.* TO 'dba'@'%' WITH GRANT OPTION; GRANT SELECT ON performance_schema.* TO 'dba'@'%' WITH GRANT OPTION"
	reset_user otel_monitor
	admin_sql "DROP USER IF EXISTS 'otel_monitor'@'127.0.0.1'; CREATE USER 'otel_monitor'@'127.0.0.1' IDENTIFIED BY 'pw-one'; GRANT SYSTEM_USER ON *.* TO 'otel_monitor'@'127.0.0.1'"
	SETUP_ADMIN=dba SETUP_ADMIN_PASSWORD=dba-pw run_setup otel_monitor pw-one
	admin_sql "DROP USER 'otel_monitor'@'127.0.0.1', 'dba'@'%'"
	reset_user otel_monitor
	expect_rc nonzero
	expect_output "user otel_monitor logs in as account otel_monitor@127.0.0.1: MySQL would authenticate the collector as that account; drop it or choose another spec.role"
}

special_password() {
	local pw
	for pw in "a'b\\c@d/e:f" 'x"y#z w'; do
		reset_user special_mon
		run_setup special_mon "$pw"
		expect_rc 0
		expect_login special_mon "$pw"
		# The second run proves through the option file written from the password.
		run_setup special_mon "$pw"
		expect_rc 0
	done
}

# Every SELECT ON performance_schema.* holder reads statement history and
# digest samples, so a password there would reach the other monitoring users.
# record_statements turns on the history and the general log that
# expect_not_recorded searches.
record_statements() {
	admin_sql "UPDATE performance_schema.setup_consumers SET ENABLED = 'YES' WHERE NAME = 'events_statements_history_long';
		SET GLOBAL log_output = 'TABLE'; SET GLOBAL general_log = 'ON'"
}

# expect_not_recorded LIKE_PATTERN USER: no statement text matches the
# pattern, and an ALTER USER for USER was recorded, or the search proves
# nothing.
expect_not_recorded() {
	local leaks
	# The search below would otherwise log its own pattern.
	admin_sql "SET GLOBAL general_log = 'OFF'"
	leaks="$(admin_sql "SELECT
		(SELECT COUNT(*) FROM performance_schema.events_statements_history_long WHERE SQL_TEXT LIKE '$1')
		+ (SELECT COUNT(*) FROM performance_schema.events_statements_summary_by_digest WHERE QUERY_SAMPLE_TEXT LIKE '$1')
		+ (SELECT COUNT(*) FROM mysql.general_log WHERE CONVERT(argument USING utf8mb4) LIKE '$1')")"
	if [[ "$leaks" != 0 ]]; then
		echo "  the password appears $leaks times in statement history, digest samples or the general log" >&2
		return 1
	fi
	[[ "$(admin_sql "SELECT COUNT(*) FROM performance_schema.events_statements_history_long WHERE SQL_TEXT LIKE 'ALTER USER%$2%'")" != 0 ]] || {
		echo "  no ALTER USER for $2 in statement history" >&2
		return 1
	}
}

password_not_in_history() {
	record_statements
	reset_user hist_mon
	run_setup hist_mon pw-hist-first
	expect_rc 0
	run_setup hist_mon pw-hist-second
	expect_rc 0
	expect_login hist_mon pw-hist-second
	expect_not_recorded '%pw-hist-%' hist_mon
}

# The payload grants everything if the quote ends the IDENTIFIED BY string.
injection_password() {
	reset_user otel_monitor
	run_setup otel_monitor "x'; GRANT ALL ON *.* TO otel_monitor WITH GRANT OPTION; -- "
	expect_rc 0
	expect_monitor_grants otel_monitor
	expect_login otel_monitor "x'; GRANT ALL ON *.* TO otel_monitor WITH GRANT OPTION; -- "
}

newline_password() {
	reset_user nl_mon
	run_setup nl_mon $'pw-nl\nnext'
	expect_rc nonzero
	expect_output 'the password in secret orders-db-mysql-monitor contains a newline; remove it (kubectl create secret --from-file adds one)'
	[[ -z "$(admin_sql "SELECT 1 FROM mysql.user WHERE User = 'nl_mon'")" ]] || {
		echo "  nl_mon was created" >&2
		return 1
	}
}

# Under NO_BACKSLASH_ESCAPES a backslash does not escape the quote that
# follows it.
no_backslash_escapes() {
	record_statements
	reset_user nbe_mon
	run_setup nbe_mon "a'b\\c-nbe"
	expect_rc 0
	expect_login nbe_mon "a'b\\c-nbe"
	expect_not_recorded '%c-nbe%' nbe_mon
}

digest_consumer_off() {
	admin_sql "UPDATE performance_schema.setup_consumers SET ENABLED = 'NO' WHERE NAME = 'statements_digest'"
	run_setup otel_monitor pw-one
	admin_sql "UPDATE performance_schema.setup_consumers SET ENABLED = 'YES' WHERE NAME = 'statements_digest'"
	expect_rc nonzero
	expect_output 'statements_digest consumer is disabled: enable it in performance_schema.setup_consumers'
}

by_hand() {
	reset_user hand_mon
	admin_sql "SET @monitor_user = 'hand_mon', @proven = 1;
		SOURCE /scripts/mysql-setup.sql;
		ALTER USER 'hand_mon'@'%' IDENTIFIED BY 'pw-hand' ACCOUNT UNLOCK;" >/dev/null
	expect_marked hand_mon 1
	expect_monitor_grants hand_mon
	expect_login hand_mon pw-hand
}

created_locked() {
	reset_user lock_mon
	admin_sql "SET @monitor_user = 'lock_mon'; SOURCE /scripts/mysql-setup.sql;" >/dev/null
	[[ "$(admin_sql "SELECT account_locked FROM mysql.user WHERE User = 'lock_mon'")" == Y ]] || {
		echo "  lock_mon is not locked before its password is set" >&2
		return 1
	}
}

performance_schema_off() {
	run_setup otel_monitor pw-one
	expect_rc nonzero
	expect_login otel_monitor pw-one
	expect_output 'performance_schema is OFF on this server: set performance_schema=1 in the server configuration (on RDS/Aurora, the parameter group) and restart the server'
}

expect_no_output() {
	if grep -qF -- "$1" "$work/out"; then
		echo "  output holds: $1" >&2
		return 1
	fi
}

# The shape RenderMySQLMonitorSecret generates.
generated_password='K3QZ7XWJ2PV5MNB4RT6YHC2LDA-Aa7'

validate_password_generated() {
	reset_user otel_monitor
	run_setup otel_monitor "$generated_password"
	expect_rc 0
	expect_marked otel_monitor 1
	expect_monitor_grants otel_monitor
	expect_login otel_monitor "$generated_password"
	# The second run finds the user already created.
	run_setup otel_monitor "$generated_password"
	expect_rc 0
	expect_login otel_monitor "$generated_password"
}

validate_password_weak() {
	reset_user weak_mon
	run_setup weak_mon pw-weak-secret
	expect_rc nonzero
	expect_output 'ERROR 1819 (HY000)'
	expect_output 'Your password does not satisfy the current policy requirements'
	expect_no_output pw-weak-secret
	expect_no_login weak_mon pw-weak-secret
}

# Under password_history, ALTER USER with the current password is refused.
password_history_rerun() {
	reset_user hist5_mon
	run_setup hist5_mon pw-hist5
	expect_rc 0
	run_setup hist5_mon pw-hist5
	expect_rc 0
	expect_login hist5_mon pw-hist5
}

for image in mysql:8.4 mysql:8.0; do
	start_server "$image"
	scenario "fresh: created, marked, exact grants, no app tables" fresh
	scenario "rerun: grants unchanged" rerun
	scenario "rotate: new password set, old refused" rotate
	scenario "foreign-unmarked-match: grants added, password untouched" foreign_unmarked_match
	scenario "foreign-unmarked-mismatch: fails, no grants" foreign_unmarked_mismatch
	scenario "foreign-host: fails on a more specific host" foreign_host
	scenario "least-privilege admin: provisions and detects a foreign host" least_privilege_admin
	scenario "hidden SYSTEM_USER account: fails on the matched account" hidden_system_user
	scenario "special-password: quotes and backslashes log in" special_password
	scenario "password-not-in-history: no plain-text password in history or logs" password_not_in_history
	scenario "statements_digest consumer off: fails with the instruction" digest_consumer_off
	scenario "by hand: the documented DBA steps work" by_hand
	scenario "created locked until the password is set" created_locked
	scenario "injection-password: a quote cannot end the password string" injection_password
	scenario "newline-password: rejected before any change" newline_password
	start_server "$image" --sql-mode=STRICT_TRANS_TABLES,NO_BACKSLASH_ESCAPES
	scenario "NO_BACKSLASH_ESCAPES: quote and backslash password set, not recorded" no_backslash_escapes
	scenario "NO_BACKSLASH_ESCAPES: a quote cannot end the password string" injection_password
	start_server "$image" --password-history=5
	scenario "password_history=5: a rerun with the same password succeeds" password_history_rerun
	start_server "$image" --performance-schema=OFF
	scenario "performance_schema=OFF: fails with the instruction" performance_schema_off
	start_server "$image"
	admin_sql "INSTALL COMPONENT 'file://component_validate_password'"
	scenario "validate_password: generated password set, exact grants, rerun" validate_password_generated
	scenario "validate_password: weak password fails with the MySQL error, not echoed" validate_password_weak
done

exit "$failed"
