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
	// PostgresMonitoringLabel carries the owning CR's name on the Secret,
	// ConfigMap and setup Jobs, so the controller can list its Jobs.
	PostgresMonitoringLabel = "observability.tsuga.com/postgres-monitoring"
	// PostgresAdminSecretLabel must be "true" on a Secret before a CR may
	// name it as adminSecretRef. Otherwise anyone able to create the CR could
	// send any Secret in the namespace to a host they choose.
	PostgresAdminSecretLabel = "observability.tsuga.com/postgres-admin"
	// PostgresCredentialsSecretLabel must be "true" on a Secret before a CR
	// may name it as passwordSecretRef or mount it through tls.volume, for the
	// same reason.
	PostgresCredentialsSecretLabel = "observability.tsuga.com/postgres-credentials"

	PostgresDefaultRole = "otel_monitor"
	// PostgresRoleMarker is the comment the setup SQL puts on a role it
	// created. Only roles carrying it get their password changed.
	PostgresRoleMarker = "managed-by: tsuga-operator"
	// PostgresTLSMountPath is where the TLS volume is mounted, read-only, in
	// the collector and the setup Job.
	PostgresTLSMountPath = "/etc/tsuga/pg-tls"

	postgresTLSVolume = "pg-tls"
	// postgresCollectorGID is the group the contrib collector image runs as.
	postgresCollectorGID = int64(10001)

	postgresSSLDisable    = "disable"
	postgresSSLRequire    = "require"
	postgresSSLVerifyFull = "verify-full"
)

// ResolvePostgres fills the defaults the CRD also declares, for callers that
// never went through API server defaulting (tests, and the zero value).
func ResolvePostgres(spec v1alpha1.TsugaPostgresMonitoringSpec) v1alpha1.TsugaPostgresMonitoringSpec {
	if spec.Port == 0 {
		spec.Port = 5432
	}
	if spec.Database == "" {
		spec.Database = "postgres"
	}
	if spec.SSLMode == "" {
		spec.SSLMode = postgresSSLRequire
	}
	if spec.Role == "" {
		spec.Role = PostgresDefaultRole
	}
	if spec.Mode == "" {
		spec.Mode = modeDeployment
	}
	if spec.Provisioning.Mode == "" {
		spec.Provisioning.Mode = ProvisioningManaged
	}
	return spec
}

// PostgresMonitorSecretName is the Secret holding the generated otel_monitor
// password.
func PostgresMonitorSecretName(name string) string {
	return name + "-pg-monitor"
}

// PostgresPasswordSecretName is the Secret holding the monitor role's
// password: the user's passwordSecretRef, else the generated one.
func PostgresPasswordSecretName(spec v1alpha1.TsugaPostgresMonitoringSpec, name string) string {
	if spec.PasswordSecretRef != nil {
		return spec.PasswordSecretRef.Name
	}
	return PostgresMonitorSecretName(name)
}

func postgresTLSPath(file string) string {
	return PostgresTLSMountPath + "/" + file
}

// PostgresTLSSecretNames returns the Secrets spec.tls.volume mounts, directly
// or through a projected volume.
func PostgresTLSSecretNames(spec v1alpha1.TsugaPostgresMonitoringSpec) []string {
	if spec.TLS == nil {
		return nil
	}
	return tlsSecretNames(spec.TLS.Volume)
}

// postgresTLSVolumeAndMount returns the volume carrying the TLS files and its
// read-only mount, or nil when spec.TLS is unset.
func postgresTLSVolumeAndMount(spec v1alpha1.TsugaPostgresMonitoringSpec) (*corev1.Volume, *corev1.VolumeMount) {
	if spec.TLS == nil {
		return nil, nil
	}
	return tlsVolumeAndMount(spec.TLS.Volume, postgresTLSVolume, PostgresTLSMountPath, spec.TLS.KeyFile != "")
}

// postgresTLSSettings returns the receiver tls map and the DSN sslmode tail
// (the sslmode value plus any sslrootcert, sslcert and sslkey) for spec.
func postgresTLSSettings(spec v1alpha1.TsugaPostgresMonitoringSpec) (map[string]interface{}, string) {
	if spec.SSLMode == postgresSSLDisable {
		return map[string]interface{}{"insecure": true}, spec.SSLMode
	}
	// Matches libpq: require encrypts without verifying the certificate.
	// verify-full must say false: the receiver defaults it to true.
	tls := map[string]interface{}{
		"insecure":             false,
		"insecure_skip_verify": spec.SSLMode == postgresSSLRequire,
	}
	dsn := spec.SSLMode
	if spec.TLS == nil {
		return tls, dsn
	}
	if spec.SSLMode == postgresSSLVerifyFull && spec.TLS.CAFile != "" {
		tls["ca_file"] = postgresTLSPath(spec.TLS.CAFile)
		dsn += " sslrootcert=" + postgresTLSPath(spec.TLS.CAFile)
	}
	if spec.TLS.CertFile != "" {
		tls["cert_file"] = postgresTLSPath(spec.TLS.CertFile)
		dsn += " sslcert=" + postgresTLSPath(spec.TLS.CertFile)
	}
	if spec.TLS.KeyFile != "" {
		tls["key_file"] = postgresTLSPath(spec.TLS.KeyFile)
		dsn += " sslkey=" + postgresTLSPath(spec.TLS.KeyFile)
	}
	return tls, dsn
}

// RenderPostgresCollector builds the OpenTelemetryCollector that scrapes one
// Postgres server and forwards to the node agent. A sidecar collector connects
// to its own pod, by the pod name the OpenTelemetry Operator sets. The
// collector holds no Tsuga credentials: the agent adds cluster enrichment and
// the API key. spec must be resolved with ResolvePostgres.
func RenderPostgresCollector(name, namespace string, spec v1alpha1.TsugaPostgresMonitoringSpec, image, agentEndpoint string) (*unstructured.Unstructured, error) {
	tlsConfig, dsnTLS := postgresTLSSettings(spec)
	connectHost := spec.Host
	if spec.Mode == CollectorSidecar {
		connectHost = "${env:OTEL_RESOURCE_ATTRIBUTES_POD_NAME}"
	}
	// The values spliced into the config are restricted by CRD patterns (host,
	// database, role, TLS file paths), so plain string substitution cannot
	// inject extra DSN or YAML tokens.
	r := strings.NewReplacer(
		"__PG_USER__", spec.Role,
		"__PG_CONNECT_HOST__", connectHost,
		"__PG_HOST__", spec.Host,
		"__PG_PORT__", strconv.Itoa(int(spec.Port)),
		"__PG_DATABASE__", spec.Database,
		"__PG_SSLMODE__", dsnTLS,
		"__AGENT_ENDPOINT__", agentEndpoint,
	)
	var config map[string]interface{}
	if err := yaml.Unmarshal([]byte(r.Replace(assets.PostgresConfig)), &config); err != nil {
		return nil, fmt.Errorf("parse postgres collector config: %w", err)
	}
	_ = unstructured.SetNestedMap(config, tlsConfig, "receivers", "postgresql", "tls")
	passwordSecret := PostgresPasswordSecretName(spec, name)
	p := dbCollectorParams{
		Name:      name,
		Namespace: namespace,
		Suffix:    "-pg",
		Mode:      spec.Mode,
		Image:     cmp.Or(spec.Image, image),
		Config:    config,
		Env: []interface{}{
			passwordEnv("OTEL_MONITOR_PASSWORD", passwordSecret),
			// lib/pq reads PGPASSWORD for the sql_query receivers, whose
			// unquoted key=value DSNs cannot hold an arbitrary password.
			passwordEnv("PGPASSWORD", passwordSecret),
			nodeNameEnv(),
		},
		Resources:         spec.Resources,
		NodeSelector:      spec.NodeSelector,
		Tolerations:       spec.Tolerations,
		ExtraExtensions:   spec.ExtraExtensions,
		ServiceExtensions: spec.ServiceExtensions,
	}
	p.Volume, p.Mount = postgresTLSVolumeAndMount(spec)
	if spec.TLS != nil && spec.TLS.KeyFile != "" {
		// libpq and lib/pq accept a root-owned key up to 0640; fsGroup makes
		// the 0440 key readable to the non-root UID.
		gid := postgresCollectorGID
		p.FSGroup = &gid
	}
	return renderDBCollector(p)
}

const (
	postgresSetupImage  = "postgres:17"
	postgresSetupSQLKey = "monitoring-setup.sql"
	postgresSetupVolume = "setup"
	postgresUID         = int64(999)
)

// postgresSetupScript runs the setup SQL driven by libpq env vars, so no
// credential appears in the pod spec. The password reaches psql's \password on
// stdin, which sends the server a hash only.
//
// proven is on once a login with the Secret's password succeeds and a login
// with a random one fails: under pg_hba trust or cert auth any password logs
// in, which proves nothing. Only a proven role is adopted (adopt=on marks a
// pre-marker otel_monitor) or, when unmarked, given pg_monitor.
//
// pg_isready reports a client-side TLS error as "no response", so the wait is
// bounded: after two minutes psql runs anyway and prints the real error.
const postgresSetupScript = `set -e
i=0
until pg_isready || [ "$i" -ge 60 ]; do i=$((i + 1)); sleep 2; done
proven=off
if PGUSER="$MONITOR_ROLE" PGPASSWORD="$OTEL_MONITOR_PASSWORD" psql -c "SELECT 1" > /dev/null 2>&1 &&
  ! PGUSER="$MONITOR_ROLE" PGPASSWORD="$(cat /proc/sys/kernel/random/uuid)" psql -c "SELECT 1" > /dev/null 2>&1; then
  proven=on
fi
adopt=off
if [ "$ADOPT_LEGACY_ROLE" = on ]; then adopt=$proven; fi
printf '%s\n%s\n' "$OTEL_MONITOR_PASSWORD" "$OTEL_MONITOR_PASSWORD" |
  psql -v ON_ERROR_STOP=1 -v role="$MONITOR_ROLE" -v set_password=on -v proven="$proven" -v adopt="$adopt" -f /scripts/` + postgresSetupSQLKey + `
if ! PGUSER="$MONITOR_ROLE" PGPASSWORD="$OTEL_MONITOR_PASSWORD" psql -c "SELECT 1" > /dev/null; then
  echo "role $MONITOR_ROLE exists, is not managed by tsuga-operator, and the password in the Secret does not match" >&2
  exit 1
fi
usable=$(PGUSER="$MONITOR_ROLE" PGPASSWORD="$OTEL_MONITOR_PASSWORD" psql -Atc "SELECT pg_has_role('pg_monitor', 'MEMBER') AND has_schema_privilege('otel', 'USAGE') AND has_function_privilege('otel.pg_top_queries()', 'EXECUTE')" || true)
if [ "$usable" != t ]; then
  echo "role $MONITOR_ROLE is not in pg_monitor or cannot use the otel schema; when another admin created otel, run setup as that admin" >&2
  exit 1
fi
`

func postgresLabels(name string) map[string]string {
	return map[string]string{PostgresMonitoringLabel: name}
}

func postgresSetupName(name string) string {
	return name + "-pg-setup"
}

// RenderPostgresMonitorSecret returns the otel_monitor password Secret with a
// fresh random password. The controller only ever creates it, so the password
// is generated once per Secret.
func RenderPostgresMonitorSecret(name, namespace string) *corev1.Secret {
	return renderMonitorSecret(PostgresMonitorSecretName(name), namespace, postgresLabels(name), rand.Text())
}

// RenderPostgresSetupConfigMap returns the ConfigMap the setup Job mounts the
// provisioning SQL from.
func RenderPostgresSetupConfigMap(name, namespace string) *corev1.ConfigMap {
	return renderSetupConfigMap(postgresSetupName(name), namespace, postgresLabels(name), postgresSetupSQLKey, assets.PostgresSetupSQL)
}

// postgresSetupHash hashes the setup Job's inputs into its name.
// Callers must resolve spec.Provisioning.AdminSecretRef to non-nil first.
func postgresSetupHash(spec v1alpha1.TsugaPostgresMonitoringSpec) string {
	passwordSecret := ""
	if spec.PasswordSecretRef != nil {
		passwordSecret = spec.PasswordSecretRef.Name
	}
	tls, _ := json.Marshal(spec.TLS)
	return setupHash(assets.PostgresSetupSQL, spec.Host, spec.Port, spec.Database, spec.SSLMode,
		spec.Provisioning.AdminSecretRef.Name, spec.Role, passwordSecret, string(tls))
}

// RenderPostgresSetupJob returns the Job that creates the monitoring role, the
// pg_stat_statements extension and the otel functions, and sets the role's
// password when the operator created the role. spec must be resolved with
// ResolvePostgres.
func RenderPostgresSetupJob(name, namespace string, spec v1alpha1.TsugaPostgresMonitoringSpec) (*batchv1.Job, error) {
	if spec.Provisioning.AdminSecretRef == nil {
		return nil, errors.New("provisioning.adminSecretRef is required when provisioning.mode is managed")
	}
	admin := spec.Provisioning.AdminSecretRef.Name
	adopt := "off"
	if spec.Role == PostgresDefaultRole && spec.PasswordSecretRef == nil {
		adopt = "on"
	}
	env := []corev1.EnvVar{
		{Name: "PGHOST", Value: spec.Host},
		{Name: "PGPORT", Value: strconv.Itoa(int(spec.Port))},
		{Name: "PGDATABASE", Value: spec.Database},
		{Name: "PGSSLMODE", Value: spec.SSLMode},
		secretEnv("PGUSER", admin, "username"),
		secretEnv("PGPASSWORD", admin, dbPasswordKey),
		{Name: "MONITOR_ROLE", Value: spec.Role},
		secretEnv("OTEL_MONITOR_PASSWORD", PostgresPasswordSecretName(spec, name), dbPasswordKey),
		{Name: "ADOPT_LEGACY_ROLE", Value: adopt},
	}
	// The CRD requires caFile for managed verify-full: the image has no
	// system CA store for PGSSLROOTCERT=system to use.
	if spec.TLS != nil && spec.TLS.CAFile != "" {
		env = append(env, corev1.EnvVar{Name: "PGSSLROOTCERT", Value: postgresTLSPath(spec.TLS.CAFile)})
	}
	if spec.TLS != nil && spec.TLS.CertFile != "" {
		env = append(env, corev1.EnvVar{Name: "PGSSLCERT", Value: postgresTLSPath(spec.TLS.CertFile)})
	}
	if spec.TLS != nil && spec.TLS.KeyFile != "" {
		env = append(env, corev1.EnvVar{Name: "PGSSLKEY", Value: postgresTLSPath(spec.TLS.KeyFile)})
	}
	mounts := []corev1.VolumeMount{{Name: postgresSetupVolume, MountPath: "/scripts", ReadOnly: true}}
	volumes := []corev1.Volume{{
		Name: postgresSetupVolume,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: postgresSetupName(name)},
			},
		},
	}}
	if volume, mount := postgresTLSVolumeAndMount(spec); volume != nil {
		volumes = append(volumes, *volume)
		mounts = append(mounts, *mount)
	}
	var podSecurityContext *corev1.PodSecurityContext
	if spec.TLS != nil && spec.TLS.KeyFile != "" {
		// libpq accepts a root-owned key up to 0640; fsGroup makes the 0440
		// key readable to UID 999.
		gid := postgresUID
		podSecurityContext = &corev1.PodSecurityContext{FSGroup: &gid}
	}
	return renderSetupJob(setupJob{
		Name:               postgresSetupName(name) + "-" + postgresSetupHash(spec),
		Namespace:          namespace,
		Image:              postgresSetupImage,
		Script:             postgresSetupScript,
		Labels:             postgresLabels(name),
		UID:                postgresUID,
		Env:                env,
		Mounts:             mounts,
		Volumes:            volumes,
		PodSecurityContext: podSecurityContext,
	}), nil
}
