package e2efull

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const mysqlNamespace = "e2e-mysql"

// The metric names come from internal/collection/assets/mysql-config.yaml.
// mysql.threads and mysql.uptime are enabled by default in the mysql receiver;
// mysql.query.calls and mysql.client.connection.count come from the sql_query
// receiver. Confirm them with `tsuga metrics list` on the first e2e run.
const (
	mysqlThreadsMetric     = "mysql.threads"
	mysqlUptimeMetric      = "mysql.uptime"
	mysqlQueryCallsMetric  = "mysql.query.calls"
	mysqlConnectionsMetric = "mysql.client.connection.count"
)

// tierMySQLSpecs registers the MySQL spec; see tierASpecs for why tiers are
// functions rather than top-level containers.
func tierMySQLSpecs() {
	Describe("MySQL monitoring", Ordered, Label("mysql"), func() {
		var mysqlCluster string

		BeforeAll(func() {
			By("applying an all-on collector config for the MySQL collectors to forward through")
			baseline := CollectorScenarios(runID)[0]
			baseline.ClusterName = runID + "-mysql"
			Expect(applyYAML(renderCollectorConfig(baseline, cli.Config().OTLPEndpoint, operatorNS))).To(Succeed())
			DeferCleanup(func() {
				_, _ = kubectl("delete", "tsugacollectorconfig", collectorConfigName,
					"--ignore-not-found", "--timeout=60s")
				_ = waitForCollectorsGone(operatorNS, 90*time.Second)
			})
			Expect(waitForCRPhase("tsugacollectorconfig", "", collectorConfigName,
				"Ready", collectorTimeout)).To(Succeed())
			Expect(waitForCollectorReady(operatorNS, "tsuga-agent", collectorTimeout)).To(Succeed())
			mysqlCluster = baseline.ClusterName

			By("deploying MySQL and its TsugaMySQLMonitoring")
			Expect(applyYAML(renderMySQLFixture(mysqlNamespace))).To(Succeed())
			DeferCleanup(func() {
				_, _ = kubectl("delete", "namespace", mysqlNamespace, "--ignore-not-found", "--timeout=120s")
			})
			Expect(applyYAML(renderMySQLMonitoring(mysqlNamespace))).To(Succeed())
			Expect(waitForCRPhase("tsugamysqlmonitoring", mysqlNamespace, "e2e-mysql",
				"Ready", crTimeout)).To(Succeed())

			By("deploying a CA-signed MySQL and a verify-identity TsugaMySQLMonitoring")
			tlsFixture, err := renderMySQLTLSFixture(mysqlNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(applyYAML(tlsFixture)).To(Succeed())
			Expect(waitForCRPhase("tsugamysqlmonitoring", mysqlNamespace, "e2e-mysql-verify",
				"Ready", crTimeout)).To(Succeed())
		})

		It("delivers MySQL metrics to Tsuga", func() {
			host := fmt.Sprintf("mysql.%s.svc", mysqlNamespace)
			for _, metric := range []string{mysqlThreadsMetric, mysqlQueryCallsMetric, mysqlConnectionsMetric} {
				Eventually(func() (int, error) {
					return cli.CountMetricSeriesWhere(metric, mysqlCluster,
						fmt.Sprintf("context.server.address:%q", host), "-15m")
				}, ingestTimeout(), signalPollInterval).Should(BeNumerically(">", 0),
					fmt.Sprintf("no %s series from %s reached Tsuga", metric, host))
			}
		})

		It("delivers metrics over verify-identity", func() {
			host := fmt.Sprintf("%s.%s.svc", mysqlTLSHost, mysqlNamespace)
			Eventually(func() (int, error) {
				return cli.CountMetricSeriesWhere(mysqlUptimeMetric, mysqlCluster,
					fmt.Sprintf("context.server.address:%q", host), "-15m")
			}, ingestTimeout(), signalPollInterval).Should(BeNumerically(">", 0),
				fmt.Sprintf("no %s series from %s reached Tsuga", mysqlUptimeMetric, host))
		})
	})
}
