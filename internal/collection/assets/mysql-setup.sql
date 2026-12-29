-- MySQL monitoring setup for OpenTelemetry
-- Run this as an admin holding CREATE USER and PROCESS, REPLICATION CLIENT
-- and SELECT ON performance_schema.* WITH GRANT OPTION (the master user on
-- RDS/Aurora; confirm your provider's admin user holds these). Requires MySQL 8.0.30+.
-- Safe to re-run (all statements are idempotent).
--
-- Session variables, set on the same connection before this file runs:
--   @monitor_user  monitoring user name, required
--   @proven        1/0, default 1; 0 keeps the grants from an existing user
--                  this file did not create
--
-- By hand:
--   mysql> SET @monitor_user = 'otel_monitor', @proven = 1;
--   mysql> SOURCE mysql-setup.sql;
--   mysql> ALTER USER 'otel_monitor'@'%' IDENTIFIED BY '<password>' ACCOUNT UNLOCK;
-- The user is created locked, so it cannot log in before its password is set.
-- It is created with a random password, which this file prints: that password
-- is a throwaway, replaced by the ALTER USER above. An empty password would
-- fail on servers running the validate_password component.
-- Set the password only with ALTER USER ... IDENTIFIED BY: MySQL rewrites that
-- statement in its statement history and logs, and would not rewrite a
-- password passed any other way.

SET @proven = COALESCE(@proven, 1);
SET @monitor_account = CONCAT(QUOTE(@monitor_user), '@''%''');

-- ---------------------------------------------------------------------------
-- 1. Monitoring user
--
-- A user this file creates carries the attribute
-- {"managed-by":"tsuga-operator"}. A user without it belongs to someone else
-- (a DBA) and its password is never changed by the operator.
-- ---------------------------------------------------------------------------

-- With validate_password, CREATE USER IF NOT EXISTS ... RANDOM PASSWORD fails
-- on an existing user, so it runs only when the user is new.
SELECT COUNT(*) INTO @exists
FROM information_schema.USER_ATTRIBUTES
WHERE USER = @monitor_user
  AND HOST = '%';

SET @stmt = IF(@exists = 0, CONCAT('CREATE USER IF NOT EXISTS ', @monitor_account,
    ' IDENTIFIED BY RANDOM PASSWORD ACCOUNT LOCK ATTRIBUTE ''{"managed-by":"tsuga-operator"}'''), 'DO 0');
PREPARE stmt FROM @stmt;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SELECT COUNT(*) INTO @managed
FROM information_schema.USER_ATTRIBUTES
WHERE USER = @monitor_user
  AND HOST = '%'
  AND JSON_UNQUOTE(JSON_EXTRACT(ATTRIBUTE, '$."managed-by"')) = 'tsuga-operator';

-- ---------------------------------------------------------------------------
-- 2. Grants
--
-- Server status, processlist, replica status and performance_schema only:
-- no SELECT on application schemas. An unmarked user gets them only once a
-- login with the Secret's password has proven it is the user the resource
-- means.
-- ---------------------------------------------------------------------------

SET @grant_ok = @managed > 0 OR @proven = 1;

SET @stmt = IF(@grant_ok, CONCAT('GRANT PROCESS, REPLICATION CLIENT ON *.* TO ', @monitor_account), 'DO 0');
PREPARE stmt FROM @stmt;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @stmt = IF(@grant_ok, CONCAT('GRANT SELECT ON performance_schema.* TO ', @monitor_account), 'DO 0');
PREPARE stmt FROM @stmt;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
