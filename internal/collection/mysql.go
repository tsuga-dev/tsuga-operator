package collection

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/tsuga-dev/tsuga-operator/api/v1alpha1"
	"github.com/tsuga-dev/tsuga-operator/internal/collection/assets"
)

const (
	// MySQLMonitoringLabel carries the owning CR's name on the Secret,
	// ConfigMap and setup Jobs, so the controller can list its Jobs.
	MySQLMonitoringLabel = "observability.tsuga.com/mysql-monitoring"
	// MySQLAdminSecretLabel must be "true" on a Secret before a CR may name it
	// as adminSecretRef. Otherwise anyone able to create the CR could send any
	// Secret in the namespace to a host they choose.
	MySQLAdminSecretLabel = "observability.tsuga.com/mysql-admin"
	// MySQLCredentialsSecretLabel must be "true" on a Secret before a CR may
	// name it as passwordSecretRef or mount it through tls.volume, for the
	// same reason.
	MySQLCredentialsSecretLabel = "observability.tsuga.com/mysql-credentials"

	MySQLDefaultRole = "otel_monitor"
	// MySQLTLSMountPath is where the TLS volume is mounted, read-only, in the
	// collector and the setup Job.
	MySQLTLSMountPath = "/etc/tsuga/mysql-tls"

	mySQLTLSVolume = "mysql-tls"

	mySQLSSLRequired       = "required"
	mySQLSSLVerifyIdentity = "verify-identity"
)

// ResolveMySQL fills the defaults the CRD also declares, for callers that
// never went through API server defaulting (tests, and the zero value).
func ResolveMySQL(spec v1alpha1.TsugaMySQLMonitoringSpec) v1alpha1.TsugaMySQLMonitoringSpec {
	if spec.Port == 0 {
		spec.Port = 3306
	}
	if spec.SSLMode == "" {
		spec.SSLMode = mySQLSSLRequired
	}
	if spec.Role == "" {
		spec.Role = MySQLDefaultRole
	}
	if spec.Mode == "" {
		spec.Mode = modeDeployment
	}
	if spec.Provisioning.Mode == "" {
		spec.Provisioning.Mode = ProvisioningManaged
	}
	return spec
}

// MySQLMonitorSecretName is the Secret holding the generated monitoring user
// password.
func MySQLMonitorSecretName(name string) string {
	return name + "-mysql-monitor"
}

// MySQLPasswordSecretName is the Secret holding the monitoring user's
// password: the user's passwordSecretRef, else the generated one.
func MySQLPasswordSecretName(spec v1alpha1.TsugaMySQLMonitoringSpec, name string) string {
	if spec.PasswordSecretRef != nil {
		return spec.PasswordSecretRef.Name
	}
	return MySQLMonitorSecretName(name)
}

// MySQLTLSSecretNames returns the Secrets spec.tls.volume mounts, directly or
// through a projected volume.
func MySQLTLSSecretNames(spec v1alpha1.TsugaMySQLMonitoringSpec) []string {
	if spec.TLS == nil {
		return nil
	}
	return tlsSecretNames(spec.TLS.Volume)
}

func mySQLLabels(name string) map[string]string {
	return map[string]string{MySQLMonitoringLabel: name}
}

// RenderMySQLMonitorSecret returns the monitoring user password Secret with a
// fresh random password. The controller only ever creates it, so the password
// is generated once per Secret. The password passes the validate_password
// MEDIUM policy: the fixed suffix holds an upper and a lower case letter, a
// digit and a special character, whatever the random part draws.
func RenderMySQLMonitorSecret(name, namespace string) *corev1.Secret {
	return renderMonitorSecret(MySQLMonitorSecretName(name), namespace, mySQLLabels(name), rand.Text()+"-Aa7")
}

// mySQLTLSSettings returns the mysql receiver tls map, the go-sql-driver tls
// DSN parameter for the sql_query receivers, and the CA file path, if any.
// The driver's tls parameter cannot name a CA file, so a custom CA reaches it
// through SSL_CERT_FILE, which Go reads as the system root set on Linux.
func mySQLTLSSettings(spec v1alpha1.TsugaMySQLMonitoringSpec) (map[string]interface{}, string, string) {
	if spec.SSLMode != mySQLSSLVerifyIdentity {
		return map[string]interface{}{"insecure": false, "insecure_skip_verify": true}, "skip-verify", ""
	}
	tls := map[string]interface{}{"insecure": false, "insecure_skip_verify": false}
	if spec.TLS == nil || spec.TLS.CAFile == "" {
		return tls, "true", ""
	}
	caFile := MySQLTLSMountPath + "/" + spec.TLS.CAFile
	tls["ca_file"] = caFile
	return tls, "true", caFile
}

// RenderMySQLCollector builds the OpenTelemetryCollector that scrapes one
// MySQL server and forwards to the node agent. A sidecar collector connects to
// its own pod, by the pod name the OpenTelemetry Operator sets. The collector
// holds no Tsuga credentials: the agent adds cluster enrichment and the API
// key. spec must be resolved with ResolveMySQL.
func RenderMySQLCollector(name, namespace string, spec v1alpha1.TsugaMySQLMonitoringSpec, image, agentEndpoint string) (*unstructured.Unstructured, error) {
	tlsConfig, sqlTLS, caFile := mySQLTLSSettings(spec)
	connectHost := spec.Host
	if spec.Mode == CollectorSidecar {
		connectHost = "${env:OTEL_RESOURCE_ATTRIBUTES_POD_NAME}"
	}
	// The values spliced into the config are restricted by CRD patterns (host,
	// role), so plain string substitution cannot inject extra YAML tokens.
	r := strings.NewReplacer(
		"__MY_USER__", spec.Role,
		"__MY_CONNECT_HOST__", connectHost,
		"__MY_HOST__", spec.Host,
		"__MY_PORT__", strconv.Itoa(int(spec.Port)),
		"__AGENT_ENDPOINT__", agentEndpoint,
	)
	var config map[string]interface{}
	if err := yaml.Unmarshal([]byte(r.Replace(assets.MySQLConfig)), &config); err != nil {
		return nil, fmt.Errorf("parse mysql collector config: %w", err)
	}
	receivers := nestedMap(config, "receivers")
	_ = unstructured.SetNestedMap(receivers, tlsConfig, "mysql", "tls")
	for key, receiver := range receivers {
		if strings.HasPrefix(key, "sql_query/") {
			_ = unstructured.SetNestedField(receiver.(map[string]interface{}), sqlTLS, "additional_params", "tls")
		}
	}
	env := []interface{}{passwordEnv("OTEL_MONITOR_PASSWORD", MySQLPasswordSecretName(spec, name)), nodeNameEnv()}
	if caFile != "" {
		env = append(env, map[string]interface{}{"name": "SSL_CERT_FILE", "value": caFile})
	}
	p := dbCollectorParams{
		Name:              name,
		Namespace:         namespace,
		Suffix:            "-mysql",
		Mode:              spec.Mode,
		Image:             cmp.Or(spec.Image, image),
		Config:            config,
		Env:               env,
		Resources:         spec.Resources,
		NodeSelector:      spec.NodeSelector,
		Tolerations:       spec.Tolerations,
		ExtraExtensions:   spec.ExtraExtensions,
		ServiceExtensions: spec.ServiceExtensions,
	}
	if spec.TLS != nil {
		p.Volume, p.Mount = tlsVolumeAndMount(spec.TLS.Volume, mySQLTLSVolume, MySQLTLSMountPath, false)
	}
	return renderDBCollector(p)
}

const (
	mySQLSetupImage  = "mysql:8.4"
	mySQLSetupSQLKey = "mysql-setup.sql"
	mySQLSetupVolume = "setup"
	mySQLWorkVolume  = "work"
	mySQLUID         = int64(999)
)

// mysqlSetupScript provisions the monitoring user from env, so no credential
// appears in the pod spec or argv. Passwords reach the client only through
// option files written by printf, a shell builtin, under umask 077 into the
// /work emptyDir; sed sees them on stdin. The password is sent to the server
// only in ALTER USER ... IDENTIFIED BY, which MySQL rewrites in its statement
// history and logs. That session first drops NO_BACKSLASH_ESCAPES from its
// sql_mode, so the backslash escaping holds, and quotes are doubled, which no
// sql_mode reads as the end of the string: a password can neither inject SQL
// nor break the statement, whose unparsed text MySQL would not rewrite.
// Passwords with a newline are rejected, since an option file value cannot
// hold one. The setup SQL's output is discarded: the CREATE USER in it
// returns the throwaway random password the user is created with.
//
// proven is 1 once a login with the Secret's password succeeds and a login
// with a random one fails. Only a proven user that this setup did not create
// gets the grants, and its password is never changed. Nor is a proven
// managed user's: its password already works, so its account is unlocked, and
// ALTER USER with the same password fails under password_history or
// password_reuse_interval.
//
// mysqladmin ping fails on a client-side TLS error as on an unreachable
// server, so the wait is bounded: after two minutes the setup runs anyway and
// prints the real error.
const mysqlSetupScript = `set -e
umask 077
nl=$(printf '\n.'); nl=${nl%.}
cr=$(printf '\r')
reject_newline() {
  case "$1" in *"$nl"* | *"$cr"*)
    echo "the password in secret $2 contains a newline; remove it (kubectl create secret --from-file adds one)" >&2
    exit 1
    ;;
  esac
}
reject_newline "$ADMIN_PASSWORD" "$ADMIN_SECRET"
reject_newline "$OTEL_MONITOR_PASSWORD" "$MONITOR_SECRET"
cnf_quote() { printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'; }
write_cnf() {
  {
    printf '[client]\nhost=%s\nport=%s\nssl-mode=%s\n' "$DB_HOST" "$DB_PORT" "$SSL_MODE"
    if [ -n "$SSL_CA" ]; then printf 'ssl-ca=%s\n' "$SSL_CA"; fi
    printf 'user="%s"\npassword="%s"\n' "$(cnf_quote "$2")" "$(cnf_quote "$3")"
  } > "$1"
}
write_cnf /work/admin.cnf "$ADMIN_USER" "$ADMIN_PASSWORD"
write_cnf /work/monitor.cnf "$MONITOR_USER" "$OTEL_MONITOR_PASSWORD"
write_cnf /work/wrong.cnf "$MONITOR_USER" "$(cat /proc/sys/kernel/random/uuid)"
admin() { mysql --defaults-extra-file=/work/admin.cnf -N -B "$@"; }
monitor() { mysql --defaults-extra-file=/work/monitor.cnf -N -B "$@"; }
i=0
until mysqladmin --defaults-extra-file=/work/admin.cnf ping > /dev/null 2>&1 || [ "$i" -ge 60 ]; do i=$((i + 1)); sleep 2; done
other=$(admin -e "SELECT HOST FROM information_schema.USER_ATTRIBUTES WHERE USER = '$MONITOR_USER' AND HOST <> '%' LIMIT 1")
if [ -n "$other" ]; then
  echo "user $MONITOR_USER also exists for host '$other': MySQL would authenticate the collector as that account; drop it or choose another spec.role" >&2
  exit 1
fi
proven=0
if monitor -e 'SELECT 1' > /dev/null 2>&1 &&
  ! mysql --defaults-extra-file=/work/wrong.cnf -N -B -e 'SELECT 1' > /dev/null 2>&1; then
  proven=1
fi
printf "SET @monitor_user = '%s', @proven = %s;\nSOURCE /scripts/` + mySQLSetupSQLKey + `;\n" "$MONITOR_USER" "$proven" | admin > /dev/null
managed=$(admin -e "SELECT COUNT(*) FROM information_schema.USER_ATTRIBUTES WHERE USER = '$MONITOR_USER' AND HOST = '%' AND JSON_UNQUOTE(JSON_EXTRACT(ATTRIBUTE, '\$.\"managed-by\"')) = 'tsuga-operator'")
if [ "$managed" = 1 ] && [ "$proven" != 1 ]; then
  pw=$(printf '%s' "$OTEL_MONITOR_PASSWORD" | sed -e 's/\\/\\\\/g' -e "s/'/''/g")
  printf "SET SESSION sql_mode = REPLACE(@@sql_mode, 'NO_BACKSLASH_ESCAPES', '');\nALTER USER '%s'@'%%' IDENTIFIED BY '%s' ACCOUNT UNLOCK;\n" "$MONITOR_USER" "$pw" | admin
elif [ "$proven" != 1 ]; then
  echo "user $MONITOR_USER exists, is not managed by tsuga-operator, and the password in the Secret does not match" >&2
  exit 1
fi
if ! monitor -e 'SELECT 1' > /dev/null; then
  if [ "$managed" = 1 ]; then
    echo "user $MONITOR_USER cannot log in with the password setup just set; see the client error above" >&2
  else
    echo "user $MONITOR_USER exists, is not managed by tsuga-operator, and the password in the Secret does not match" >&2
  fi
  exit 1
fi
matched=$(monitor -e 'SELECT CURRENT_USER()')
if [ "$matched" != "$MONITOR_USER@%" ]; then
  echo "user $MONITOR_USER logs in as account $matched: MySQL would authenticate the collector as that account; drop it or choose another spec.role" >&2
  exit 1
fi
if [ "$(monitor -e 'SELECT @@performance_schema')" != 1 ]; then
  echo "performance_schema is OFF on this server: set performance_schema=1 in the server configuration (on RDS/Aurora, the parameter group) and restart the server" >&2
  exit 1
fi
if [ "$(monitor -e "SELECT ENABLED FROM performance_schema.setup_consumers WHERE NAME = 'statements_digest'")" != YES ]; then
  echo "statements_digest consumer is disabled: enable it in performance_schema.setup_consumers" >&2
  exit 1
fi
monitor -e 'SELECT COUNT(*) FROM performance_schema.events_statements_summary_by_digest' > /dev/null
`

func mySQLSetupName(name string) string {
	return name + "-mysql-setup"
}

// RenderMySQLSetupConfigMap returns the ConfigMap the setup Job mounts the
// provisioning SQL from.
func RenderMySQLSetupConfigMap(name, namespace string) *corev1.ConfigMap {
	return renderSetupConfigMap(mySQLSetupName(name), namespace, mySQLLabels(name), mySQLSetupSQLKey, assets.MySQLSetupSQL)
}

// mysqlSetupHash hashes the setup Job's inputs into its name.
// Callers must resolve spec.Provisioning.AdminSecretRef to non-nil first.
func mysqlSetupHash(spec v1alpha1.TsugaMySQLMonitoringSpec) string {
	passwordSecret := ""
	if spec.PasswordSecretRef != nil {
		passwordSecret = spec.PasswordSecretRef.Name
	}
	tls, _ := json.Marshal(spec.TLS)
	return setupHash(assets.MySQLSetupSQL, spec.Host, spec.Port, spec.SSLMode,
		spec.Provisioning.AdminSecretRef.Name, spec.Role, passwordSecret, string(tls))
}

// RenderMySQLSetupJob returns the Job that creates the monitoring user, grants
// it the monitoring privileges and sets its password when the operator created
// the user. spec must be resolved with ResolveMySQL.
func RenderMySQLSetupJob(name, namespace string, spec v1alpha1.TsugaMySQLMonitoringSpec) (*batchv1.Job, error) {
	if spec.Provisioning.AdminSecretRef == nil {
		return nil, errors.New("provisioning.adminSecretRef is required when provisioning.mode is managed")
	}
	admin := spec.Provisioning.AdminSecretRef.Name
	sslMode := "REQUIRED"
	if spec.SSLMode == mySQLSSLVerifyIdentity {
		sslMode = "VERIFY_IDENTITY"
	}
	env := []corev1.EnvVar{
		{Name: "DB_HOST", Value: spec.Host},
		{Name: "DB_PORT", Value: strconv.Itoa(int(spec.Port))},
		{Name: "SSL_MODE", Value: sslMode},
		secretEnv("ADMIN_USER", admin, "username"),
		secretEnv("ADMIN_PASSWORD", admin, dbPasswordKey),
		{Name: "MONITOR_USER", Value: spec.Role},
		secretEnv("OTEL_MONITOR_PASSWORD", MySQLPasswordSecretName(spec, name), dbPasswordKey),
		// Secret names only, for error messages.
		{Name: "ADMIN_SECRET", Value: admin},
		{Name: "MONITOR_SECRET", Value: MySQLPasswordSecretName(spec, name)},
	}
	// The CRD requires caFile for managed verify-identity: the mysql client
	// needs an explicit --ssl-ca for VERIFY_IDENTITY.
	if spec.SSLMode == mySQLSSLVerifyIdentity && spec.TLS != nil && spec.TLS.CAFile != "" {
		env = append(env, corev1.EnvVar{Name: "SSL_CA", Value: MySQLTLSMountPath + "/" + spec.TLS.CAFile})
	}
	mounts := []corev1.VolumeMount{
		{Name: mySQLSetupVolume, MountPath: "/scripts", ReadOnly: true},
		{Name: mySQLWorkVolume, MountPath: "/work"},
	}
	volumes := []corev1.Volume{
		{
			Name: mySQLSetupVolume,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: mySQLSetupName(name)},
				},
			},
		},
		{
			Name: mySQLWorkVolume,
			// Memory-backed, so the option files holding passwords never
			// reach the node's disk.
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
		},
	}
	if spec.TLS != nil {
		volume, mount := tlsVolumeAndMount(spec.TLS.Volume, mySQLTLSVolume, MySQLTLSMountPath, false)
		volumes = append(volumes, *volume)
		mounts = append(mounts, *mount)
	}
	return renderSetupJob(setupJob{
		Name:      mySQLSetupName(name) + "-" + mysqlSetupHash(spec),
		Namespace: namespace,
		Image:     mySQLSetupImage,
		Script:    mysqlSetupScript,
		Labels:    mySQLLabels(name),
		UID:       mySQLUID,
		Env:       env,
		Mounts:    mounts,
		Volumes:   volumes,
	}), nil
}
