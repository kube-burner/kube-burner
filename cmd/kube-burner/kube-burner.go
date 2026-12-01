// Copyright 2020 The Kube-burner Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloud-bulldozer/go-commons/v2/indexers"
	uid "github.com/google/uuid"
	"github.com/kube-burner/kube-burner/v2/pkg/alerting"
	"github.com/kube-burner/kube-burner/v2/pkg/burner"
	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/measurements"
	"github.com/kube-burner/kube-burner/v2/pkg/prometheus"
	"github.com/kube-burner/kube-burner/v2/pkg/util"
	"github.com/kube-burner/kube-burner/v2/pkg/util/cluster"
	"github.com/kube-burner/kube-burner/v2/pkg/util/fileutils"
	"github.com/kube-burner/kube-burner/v2/pkg/util/metrics"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"k8s.io/client-go/kubernetes"

	_ "k8s.io/client-go/plugin/pkg/client/auth"
)

var binName = filepath.Base(os.Args[0])

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   binName,
	Short: "Burn a kubernetes cluster",
	Long: `Kube-burner 🔥

Tool aimed at stressing a kubernetes cluster by creating or deleting lots of objects.`,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		util.ConfigureLogging(cmd)
	},
}

var completionCmd = &cobra.Command{
	Use:   "completion",
	Short: "Generates completion scripts for bash shell",
	Long: `To load completion in the current shell run
. <(kube-burner completion)

To configure your bash shell to load completions for each session execute:

# kube-burner completion > /etc/bash_completion.d/kube-burner
	`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return rootCmd.GenBashCompletion(os.Stdout)
	},
}

func initCmd() *cobra.Command {
	var err error
	var clientSet kubernetes.Interface
	var kubeConfig, kubeContext string
	var metricsEndpoint, configFile, configMap, metricsProfile, alertProfile string
	var uuid, userMetadata, namespace string
	var skipTLSVerify, skipLogFile bool
	var timeout time.Duration
	var userDataFile string
	var allowMissingKeys bool
	var rc int
	var setValues []string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Launch benchmark",
		PostRun: func(cmd *cobra.Command, args []string) {
			log.Info("👋 Exiting kube-burner ", uuid)
			os.Exit(rc)
		},
		Args: cobra.NoArgs,
		PreRun: func(cmd *cobra.Command, args []string) {
			if uuid == "" {
				uuid = uid.NewString()
			}
		},
		Run: func(cmd *cobra.Command, args []string) {
			if configMap != "" {
				metricsProfile, alertProfile, err = config.FetchConfigMap(configMap, namespace)
				if err != nil {
					log.Fatal(err.Error())
				}
				// We assume configFile is config.yml
				configFile = "config.yml"
			}
			if !skipLogFile {
				util.SetupFileLogging(uuid)
			}
			setVars, err := config.ParseSetValues(setValues)
			if err != nil {
				log.Fatal(err.Error())
			}
			kubeClientProvider := config.NewKubeClientProvider(kubeConfig, kubeContext)
			clientSet, _ = kubeClientProvider.DefaultClientSet()
			configFileReader, err := fileutils.GetWorkloadReader(configFile, nil)
			if err != nil {
				log.Fatalf("Error reading configuration file %s: %s", configFile, err)
			}
			defer configFileReader.Close()
			var userDataFileReader io.ReadCloser
			if userDataFile != "" {
				userDataFileReader, err = fileutils.GetWorkloadReader(userDataFile, nil)
				if err != nil {
					log.Fatalf("Error reading user data file %s: %s", userDataFile, err)
				}
				defer userDataFileReader.Close()
			}
			// Only override global.timeout from the config file when --timeout is set explicitly.
			var timeoutOverride time.Duration
			if cmd.Flags().Changed("timeout") {
				timeoutOverride = timeout
			}
			configSpec, err := config.ParseWithUserdata(uuid, timeoutOverride, configFileReader, userDataFileReader, allowMissingKeys, nil, setVars)
			if err != nil {
				log.Error("Config error")
				fmt.Printf("%s", err.Error())
				os.Exit(1)
			}
			metricsScraper := metrics.ProcessMetricsScraperConfig(metrics.ScraperConfig{
				ConfigSpec:      &configSpec,
				MetricsEndpoint: metricsEndpoint,
				UserMetaData:    userMetadata,
				AlertProfile:    alertProfile,
				MetricsProfile:  metricsProfile,
			})
			if configSpec.GlobalConfig.ClusterHealth {
				clientSet, _ = kubeClientProvider.ClientSet(0, 0)
				util.ClusterHealthCheck(clientSet)
			}

			rc, err = burner.Run(configSpec, kubeClientProvider, metricsScraper, nil, nil)
			if err != nil {
				log.Error(err.Error())
				os.Exit(rc)
			}
		},
	}
	cmd.Flags().StringVar(&uuid, "uuid", "", "Benchmark UUID (generated automatically if not provided)")
	cmd.Flags().StringVarP(&metricsEndpoint, "metrics-endpoint", "e", "", "YAML file with a list of metric endpoints")
	cmd.Flags().BoolVar(&skipTLSVerify, "skip-tls-verify", true, "Verify prometheus TLS certificate")
	cmd.Flags().DurationVarP(&timeout, "timeout", "", 4*time.Hour, "Benchmark timeout, overrides global.timeout from the config file when set")
	cmd.Flags().StringVarP(&configFile, "config", "c", "", "Config file path or URL")
	cmd.Flags().StringVarP(&configMap, "configmap", "", "", "Configmap holding all the configuration: config.yml, metrics.yml and alerts.yml. metrics and alerts are optional")
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "default", "Namespace where the configmap is")
	cmd.Flags().StringVar(&userMetadata, "user-metadata", "", "User provided metadata file, in YAML format")
	cmd.Flags().StringVar(&kubeConfig, "kubeconfig", "", "Path to the kubeconfig file")
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "The name of the kubeconfig context to use")
	cmd.Flags().StringVar(&userDataFile, "user-data", "", "User provided data file for rendering the configuration file, in JSON or YAML format")
	cmd.Flags().BoolVar(&allowMissingKeys, "allow-missing", false, "Do not fail on missing values in the config file")
	cmd.Flags().BoolVar(&skipLogFile, "skip-log-file", false, "Skip writing to a log file")
	cmd.Flags().StringSliceVar(&setValues, "set", []string{}, "Set arbitrary key=value pairs to override values in the config file")
	cmd.Flags().SortFlags = false
	cmd.MarkFlagsMutuallyExclusive("config", "configmap")
	return cmd
}

func healthCheck() *cobra.Command {
	var kubeConfig, kubeContext string
	var skipLogFile bool
	var rc int
	cmd := &cobra.Command{
		Use:   "health-check",
		Short: "Check for Health Status of the cluster",
		PostRun: func(cmd *cobra.Command, args []string) {
			log.Info("👋 Exiting kube-burner ")
			os.Exit(rc)
		},
		Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			var uuid = uid.NewString()
			if !skipLogFile {
				util.SetupFileLogging(uuid)
			}
			clientSet, _ := config.NewKubeClientProvider(kubeConfig, kubeContext).ClientSet(0, 0)
			util.ClusterHealthCheck(clientSet)
		},
	}
	cmd.Flags().StringVar(&kubeConfig, "kubeconfig", "", "Path to the kubeconfig file")
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "The name of the kubeconfig context to use")
	cmd.Flags().BoolVar(&skipLogFile, "skip-log-file", false, "Skip writing to a log file")
	return cmd
}

func destroyCmd() *cobra.Command {
	var timeout time.Duration
	var kubeConfig, kubeContext, configFile string
	var skipLogFile bool
	var userDataFile string
	uuid := uid.NewString()
	cmd := &cobra.Command{
		Use:   "destroy",
		Short: "Destroy benchmark assets",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			if !skipLogFile {
				util.SetupFileLogging(uuid)
			}
			kubeClientProvider := config.NewKubeClientProvider(kubeConfig, kubeContext)
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			configFileReader, err := fileutils.GetWorkloadReader(configFile, nil)
			if err != nil {
				log.Fatalf("Error reading configuration file %s: %s", configFile, err)
			}
			defer configFileReader.Close()
			var userDataFileReader io.ReadCloser
			if userDataFile != "" {
				userDataFileReader, err = fileutils.GetWorkloadReader(userDataFile, nil)
				if err != nil {
					log.Fatalf("Error reading user data file %s: %s", userDataFile, err)
				}
				defer userDataFileReader.Close()
			}
			configSpec, err := config.ParseWithUserdata(uuid, timeout, configFileReader, userDataFileReader, true, nil, nil)
			if err != nil {
				log.Error("Config error")
				fmt.Printf("%s", err.Error())
				os.Exit(1)
			}
			if err := burner.Destroy(ctx, configSpec, kubeClientProvider); err != nil {
				log.Fatal(err.Error())
			}
		},
	}
	cmd.Flags().StringVar(&userDataFile, "user-data", "", "User provided data file for rendering the configuration file, in JSON or YAML format")
	cmd.Flags().DurationVarP(&timeout, "timeout", "", 4*time.Hour, "Deletion timeout")
	cmd.Flags().StringVar(&kubeConfig, "kubeconfig", "", "Path to the kubeconfig file")
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "The name of the kubeconfig context to use")
	cmd.Flags().BoolVar(&skipLogFile, "skip-log-file", false, "Skip writing to a log file")
	cmd.Flags().StringVarP(&configFile, "config", "c", "", "Config file path or URL")
	cmd.MarkFlagRequired("config")
	return cmd
}

func measureCmd() *cobra.Command {
	var uuid string
	var selector string
	var configFile string
	var jobName string
	var userMetadata string
	var kubeConfig, kubeContext string
	var skipLogFile bool
	var duration time.Duration
	indexerList := make(map[string]indexers.Indexer)
	metadata := make(map[string]any)
	cmd := &cobra.Command{
		Use:   "measure",
		Short: "Take measurements for a given set of resources without running workload",
		PreRun: func(cmd *cobra.Command, args []string) {
			if uuid == "" {
				uuid = uid.NewString()
			}
		},
		PostRun: func(cmd *cobra.Command, args []string) {
			log.Info("👋 Exiting kube-burner ", uuid)
		},
		Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			if !skipLogFile {
				util.SetupFileLogging(uuid)
			}
			f, err := fileutils.GetWorkloadReader(configFile, nil)
			if err != nil {
				log.Fatalf("Error reading configuration file %s: %s", configFile, err)
			}
			configSpec, err := config.Parse(uuid, time.Hour, f)
			if err != nil {
				log.Fatal(err.Error())
			}
			for pos, indexer := range configSpec.MetricsEndpoints {
				if indexer.Type == "" {
					continue
				}
				log.Infof("📁 Creating indexer: %s", indexer.Type)
				idx, err := indexers.NewIndexer(indexer.IndexerConfig)
				if err != nil {
					log.Fatalf("Error creating indexer %d: %v", pos, err.Error())
				}
				indexerAlias := indexer.Alias
				if indexerAlias == "" {
					indexerAlias = fmt.Sprintf("indexer-%d", pos)
				}
				indexerList[indexerAlias] = *idx
			}
			if userMetadata != "" {
				metadata, err = util.ReadUserMetadata(userMetadata)
				if err != nil {
					log.Fatalf("Error reading provided user metadata: %v", err)
				}
			}
			kubeClientProvider := config.NewKubeClientProvider(kubeConfig, kubeContext)
			clientSet, _ := kubeClientProvider.DefaultClientSet()
			probeCtx, probeCancel := context.WithTimeout(cmd.Context(), configSpec.GlobalConfig.RequestTimeout)
			clusterInfo, err := cluster.Probe(probeCtx, clientSet)
			probeCancel()
			if err != nil {
				log.Warnf("Cluster probe partially failed: %v", err)
			}
			metadata = clusterInfo.ApplyMetadata(metadata)
			measurementsInstance := measurements.NewMeasurementsFactory(configSpec, metadata, nil).NewMeasurements(
				&config.Job{
					Name:    jobName,
					JobType: config.CreationJob,
				},
				kubeClientProvider,
				nil,
				selector,
			)
			measurementsInstance.Start()
			log.Infof("Running measurements for %s", duration)
			time.Sleep(duration)
			if err = measurementsInstance.Stop(); err != nil {
				log.Error(err.Error())
			}
			if indexerList != nil {
				measurementsInstance.Index(jobName, indexerList)
			}
		},
	}
	cmd.Flags().StringVar(&uuid, "uuid", "", "UUID (generated automatically if not provided)")
	cmd.Flags().StringVar(&userMetadata, "user-metadata", "", "User provided metadata file, in YAML format")
	cmd.Flags().StringVarP(&configFile, "config", "c", "config.yml", "Config file path or URL")
	cmd.Flags().StringVarP(&jobName, "job-name", "j", "kube-burner-measure", "Measure job name")
	cmd.Flags().StringVarP(&selector, "selector", "l", "", "label selector.(e.g. selects objects labeled with key1=value1)")
	cmd.Flags().StringVar(&kubeConfig, "kubeconfig", "", "Path to the kubeconfig file")
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "The name of the kubeconfig context to use")
	cmd.Flags().BoolVar(&skipLogFile, "skip-log-file", false, "Skip writing to a log file")
	cmd.Flags().DurationVar(&duration, "duration", 10*time.Minute, "Run measurements for the specified duration")
	return cmd
}

func indexCmd() *cobra.Command {
	var url, metricsEndpoint, metricsProfile, jobName string
	var start, end int64
	var username, password, uuid, token, tokenFile, userMetadata string
	var esServer, esIndex, metricsDirectory string
	var configSpec config.Spec
	var skipTLSVerify, skipLogFile bool
	var prometheusStep time.Duration
	var tarballName string
	var indexerType string
	var indexer config.MetricsEndpoint
	cmd := &cobra.Command{
		Use:   "index",
		Short: "Index kube-burner metrics",
		Long:  "If no other indexer is specified, local indexer is used by default",
		Args:  cobra.NoArgs,
		PostRun: func(cmd *cobra.Command, args []string) {
			log.Info("👋 Exiting kube-burner ", uuid)
		},
		PreRun: func(cmd *cobra.Command, args []string) {
			if uuid == "" {
				uuid = uid.NewString()
			}
		},
		Run: func(cmd *cobra.Command, args []string) {
			if !skipLogFile {
				util.SetupFileLogging(uuid)
			}
			configSpec.GlobalConfig.UUID = uuid
			metricsProfiles := strings.FieldsFunc(metricsProfile, func(r rune) bool {
				return r == ',' || r == ' '
			})
			indexer = config.MetricsEndpoint{
				Username:      username,
				Password:      password,
				Token:         token,
				TokenFile:     tokenFile,
				Step:          prometheusStep,
				Endpoint:      url,
				Metrics:       metricsProfiles,
				SkipTLSVerify: skipTLSVerify,
			}
			if esServer != "" && esIndex != "" {
				indexer.IndexerConfig = indexers.IndexerConfig{
					Type:    indexers.ElasticIndexer,
					Servers: []string{esServer},
					Index:   esIndex,
				}
			} else if indexerType == string(indexers.TSDBIndexer) {
				indexer.IndexerConfig = indexers.IndexerConfig{
					Type:             indexers.TSDBIndexer,
					MetricsDirectory: metricsDirectory,
					TarballName:      tarballName,
				}
			} else {
				indexer.IndexerConfig = indexers.IndexerConfig{
					Type:        indexers.LocalIndexer,
					TarballName: tarballName,
				}
			}
			indexer.MetricsDirectory = metricsDirectory
			configSpec.MetricsEndpoints = append(configSpec.MetricsEndpoints, indexer)
			metricsScraper := metrics.ProcessMetricsScraperConfig(metrics.ScraperConfig{
				ConfigSpec:      &configSpec,
				MetricsEndpoint: metricsEndpoint,
				UserMetaData:    userMetadata,
			})
			for _, prometheusClient := range metricsScraper.PrometheusClients {
				prometheusJob := prometheus.Job{
					Start: time.Unix(start, 0),
					End:   time.Unix(end, 0),
					JobConfig: config.Job{
						Name: jobName,
					},
				}
				if err := prometheusClient.ScrapeJobsMetrics(prometheusJob); err != nil {
					log.Fatal(err)
				}
			}
			if util.IsLocalIndexer(configSpec.MetricsEndpoints[0].Type) && tarballName != "" {
				if err := metrics.CreateTarball(configSpec.MetricsEndpoints[0].IndexerConfig); err != nil {
					log.Fatal(err)
				}
			}
		},
	}
	cmd.Flags().StringVar(&uuid, "uuid", "", "Benchmark UUID (generated automatically if not provided)")
	cmd.Flags().StringVarP(&url, "prometheus-url", "u", "", "Prometheus URL")
	cmd.Flags().StringVarP(&token, "token", "t", "", "Prometheus Bearer token")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Path to a file containing the Prometheus Bearer token (re-read on each request for token rotation)")
	cmd.Flags().StringVar(&username, "username", "", "Prometheus username for authentication")
	cmd.Flags().StringVarP(&password, "password", "p", "", "Prometheus password for basic authentication")
	cmd.Flags().StringVarP(&metricsProfile, "metrics-profile", "m", "metrics.yml", "comma-separated list of metric profiles")
	cmd.Flags().StringVarP(&metricsEndpoint, "metrics-endpoint", "e", "", "YAML file with a list of metric endpoints")
	cmd.Flags().BoolVar(&skipTLSVerify, "skip-tls-verify", true, "Verify prometheus TLS certificate")
	cmd.Flags().DurationVarP(&prometheusStep, "step", "s", 30*time.Second, "Prometheus step size")
	cmd.Flags().Int64VarP(&start, "start", "", time.Now().Unix()-3600, "Epoch start time")
	cmd.Flags().Int64VarP(&end, "end", "", time.Now().Unix(), "Epoch end time")
	cmd.Flags().StringVarP(&jobName, "job-name", "j", "kube-burner-indexing", "Indexing job name")
	cmd.Flags().StringVar(&userMetadata, "user-metadata", "", "User provided metadata file, in YAML format")
	cmd.Flags().StringVar(&metricsDirectory, "metrics-directory", "collected-metrics-{{.UUID}}", "Directory to dump the metrics files in, when using default local indexing")
	cmd.Flags().StringVar(&esServer, "es-server", "", "Elastic Search endpoint")
	cmd.Flags().StringVar(&esIndex, "es-index", "", "Elastic Search index")
	cmd.Flags().StringVar(&tarballName, "tarball-name", "", "Dump collected metrics into a tarball with the given name, requires local indexing")
	cmd.Flags().StringVar(&indexerType, "indexer-type", "local", "Indexer type: local (JSON files) or tsdb (Prometheus TSDB blocks)")
	cmd.Flags().BoolVar(&skipLogFile, "skip-log-file", false, "Skip writing to a log file")
	cmd.Flags().SortFlags = false
	return cmd
}

func importCmd() *cobra.Command {
	var tarball string
	var esServer, esIndex, metricsDirectory string
	var indexerConfig indexers.IndexerConfig
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import metrics tarball",
		Run: func(cmd *cobra.Command, args []string) {
			if esServer != "" && esIndex != "" {
				indexerConfig = indexers.IndexerConfig{
					Type:    indexers.ElasticIndexer,
					Servers: []string{esServer},
					Index:   esIndex,
				}
			} else {
				indexerConfig = indexers.IndexerConfig{
					Type:             indexers.LocalIndexer,
					MetricsDirectory: metricsDirectory,
				}
			}
			log.Infof("📁 Creating indexer: %s", indexerConfig.Type)
			indexer, err := indexers.NewIndexer(indexerConfig)
			if err != nil {
				log.Fatal(err.Error())
			}
			err = metrics.ImportTarball(tarball, indexer)
			if err != nil {
				log.Fatal(err.Error())
			}
		},
	}
	cmd.Flags().StringVar(&tarball, "tarball", "", "Metrics tarball file")
	cmd.Flags().StringVar(&metricsDirectory, "metrics-directory", "collected-metrics", "Directory to dump the metrics files in, when using default local indexing")
	cmd.Flags().StringVar(&esServer, "es-server", "", "Elastic Search endpoint")
	cmd.Flags().StringVar(&esIndex, "es-index", "", "Elastic Search index")
	cmd.MarkFlagRequired("tarball")
	return cmd
}

func alertCmd() *cobra.Command {
	var configSpec config.Spec
	var err error
	var url, alertProfile, username, password, uuid, token, tokenFile string
	var esServer, esIndex, metricsDirectory string
	var start, end int64
	var skipTLSVerify bool
	var alertM *alerting.AlertManager
	var prometheusStep time.Duration
	var indexer *indexers.Indexer
	var indexerConfig indexers.IndexerConfig
	cmd := &cobra.Command{
		Use:   "check-alerts",
		Short: "Evaluate alerts for the given time range",
		Args:  cobra.NoArgs,
		PreRun: func(cmd *cobra.Command, args []string) {
			if uuid == "" {
				uuid = uid.NewString()
			}
		},
		Run: func(cmd *cobra.Command, args []string) {
			configSpec.GlobalConfig.UUID = uuid
			if esServer != "" && esIndex != "" {
				indexerConfig = indexers.IndexerConfig{
					Type:    indexers.ElasticIndexer,
					Servers: []string{esServer},
					Index:   esIndex,
				}
			} else if metricsDirectory != "" {
				indexerConfig = indexers.IndexerConfig{
					Type:             indexers.LocalIndexer,
					MetricsDirectory: metricsDirectory,
				}
			}
			if indexerConfig.Type != "" {
				log.Infof("📁 Creating indexer: %s", indexerConfig.Type)
				indexer, err = indexers.NewIndexer(indexerConfig)
				if err != nil {
					log.Fatal(err.Error())
				}
			}
			auth := prometheus.Auth{
				Username:      username,
				Password:      password,
				Token:         token,
				TokenFile:     tokenFile,
				SkipTLSVerify: skipTLSVerify,
			}
			p, err := prometheus.NewPrometheusClient(configSpec, url, auth, prometheusStep, nil, indexer)
			if err != nil {
				log.Fatal(err)
			}
			job := prometheus.Job{
				Start: time.Unix(start, 0),
				End:   time.Unix(end, 0),
			}
			if alertM, err = alerting.NewAlertManager(alertProfile, uuid, p, indexer, nil, nil); err != nil {
				log.Fatalf("Error creating alert manager: %s", err)
			}
			err = alertM.Evaluate(job)
			log.Info("👋 Exiting kube-burner ", uuid)
			if err != nil {
				os.Exit(1)
			}
		},
	}
	cmd.Flags().StringVar(&uuid, "uuid", "", "Benchmark UUID (generated automatically if not provided)")
	cmd.Flags().StringVarP(&url, "prometheus-url", "u", "", "Prometheus URL")
	cmd.Flags().StringVarP(&token, "token", "t", "", "Prometheus Bearer token")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Path to a file containing the Prometheus Bearer token (re-read on each request for token rotation)")
	cmd.Flags().StringVar(&username, "username", "", "Prometheus username for authentication")
	cmd.Flags().StringVarP(&password, "password", "p", "", "Prometheus password for basic authentication")
	cmd.Flags().StringVarP(&alertProfile, "alert-profile", "a", "alerts.yaml", "Alert profile file or URL")
	cmd.Flags().BoolVar(&skipTLSVerify, "skip-tls-verify", true, "Verify prometheus TLS certificate")
	cmd.Flags().DurationVarP(&prometheusStep, "step", "s", 30*time.Second, "Prometheus step size")
	cmd.Flags().Int64VarP(&start, "start", "", time.Now().Unix()-3600, "Epoch start time")
	cmd.Flags().Int64VarP(&end, "end", "", time.Now().Unix(), "Epoch end time")
	cmd.Flags().StringVar(&metricsDirectory, "metrics-directory", "", "Directory to dump the alert files in, enables local indexing when specified")
	cmd.Flags().StringVar(&esServer, "es-server", "", "Elastic Search endpoint")
	cmd.Flags().StringVar(&esIndex, "es-index", "", "Elastic Search index")
	cmd.MarkFlagRequired("prometheus-url")
	cmd.MarkFlagRequired("alert-profile")
	cmd.Flags().SortFlags = false
	return cmd
}

// executes rootCmd
func main() {
	util.SetupCmd(rootCmd)
	rootCmd.AddCommand(
		initCmd(),
		measureCmd(),
		destroyCmd(),
		healthCheck(),
		indexCmd(),
		alertCmd(),
		importCmd(),
		completionCmd,
	)
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
