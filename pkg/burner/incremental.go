// Copyright 2026 The Kube-burner Authors.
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

package burner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/cloud-bulldozer/go-commons/v2/indexers"
	"github.com/cloud-bulldozer/go-commons/v2/version"
	"github.com/google/uuid"
	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/measurements"
	"github.com/kube-burner/kube-burner/v2/pkg/prometheus"
	"github.com/kube-burner/kube-burner/v2/pkg/util"
	"github.com/kube-burner/kube-burner/v2/pkg/util/fileutils"
	"github.com/kube-burner/kube-burner/v2/pkg/util/metrics"
	log "github.com/sirupsen/logrus"
)

// IterationCalculator returns the next iteration window for incremental runs.
type IterationCalculator interface {
	Next(current int) (start, end int, done bool)
}

// NewIterationCalculator returns an IterationCalculator based on job's IncrementalLoad config.
func NewIterationCalculator(ex JobExecutor) IterationCalculator {
	cfg := ex.IncrementalLoad
	startIt := cfg.StartIterations
	if startIt <= 0 {
		startIt = ex.JobIterations
	}
	totalIt := cfg.TotalIterations
	if totalIt < startIt {
		totalIt = startIt
	}
	if totalIt <= 0 {
		return &linearCalculator{start: 0, total: 0, step: 0}
	}
	if cfg.Pattern.Type == config.ExponentialPattern {
		base := 2.0
		maxInc := cfg.Pattern.Exponential.MaxIncrease
		warmup := cfg.Pattern.Exponential.WarmupSteps
		if cfg.Pattern.Exponential != nil && cfg.Pattern.Exponential.Base > 0 {
			base = cfg.Pattern.Exponential.Base
		}
		return &exponentialCalculator{start: startIt, total: totalIt, base: base, maxIncrease: maxInc, warmup: warmup, stepNo: 0}
	} else {
		step := 1
		if cfg.Pattern.Linear != nil {
			step = cfg.Pattern.Linear.StepSize
		}
		totalSteps := int(math.Ceil(float64(totalIt-startIt) / float64(step)))
		if cfg.Pattern.Linear.MinSteps > 0 && totalSteps < cfg.Pattern.Linear.MinSteps {
			remaining := totalIt - startIt
			if remaining <= 0 {
				step = totalIt
			} else {
				step = int(math.Ceil(float64(remaining) / float64(cfg.Pattern.Linear.MinSteps)))
			}
		}
		if step <= 0 {
			step = 1
		}
		return &linearCalculator{start: startIt, total: totalIt, step: step}
	}
}

// linearCalculator increments iterations by a fixed step until total is reached.
type linearCalculator struct {
	start int
	total int
	step  int
}

func (l *linearCalculator) Next(current int) (start, end int, done bool) {
	if l.total <= 0 || current == l.total {
		return 0, 0, true
	}
	// first step: create start iterations
	if current == 0 {
		next := l.start
		if next > l.total {
			next = l.total
		}
		return 0, next, false
	}
	next := current + l.step
	if next > l.total {
		next = l.total
	}
	return current, next, false
}

// exponentialCalculator increases iterations exponentially after an optional warmup.
type exponentialCalculator struct {
	start       int
	total       int
	base        float64
	maxIncrease int
	warmup      int
	stepNo      int
}

func (e *exponentialCalculator) Next(current int) (start, end int, done bool) {
	if e.total <= 0 || current == e.total {
		return 0, 0, true
	}
	if current == 0 {
		e.stepNo = 1
		next := e.start
		if next > e.total {
			next = e.total
		}
		return 0, next, false
	}
	e.stepNo++
	if e.warmup > 0 && e.stepNo <= e.warmup {
		candidate := current + e.start
		if candidate > e.total {
			candidate = e.total
		}
		return current, candidate, false
	}
	expPower := float64(e.stepNo)
	if e.warmup > 0 {
		expPower = float64(e.stepNo - e.warmup)
	}
	increase := int(math.Pow(e.base, expPower)) * e.start
	if increase <= 0 {
		increase = 1
	}
	if e.maxIncrease > 0 && increase > e.maxIncrease {
		increase = e.maxIncrease
	}
	candidate := current + increase
	if candidate > e.total {
		candidate = e.total
	}
	return current, candidate, false
}

// incrementalMode returns the effective LoadPatternMode for this job's incremental load,
// defaulting empty/unset values to RecreateLoadMode so existing configs are unaffected.
func (ex *JobExecutor) incrementalMode() config.LoadPatternMode {
	if ex.IncrementalLoad.Pattern.Mode == config.AppendLoadMode {
		return config.AppendLoadMode
	}
	return config.RecreateLoadMode
}

// incrementalStepIterationStart returns the iteration index that a step's ex.RunCreateJob
// call should start from, given the step's calculator-provided start/end window:
//   - recreate mode: always 0, so the full cumulative total is (re)created under the step's new run-id.
//   - append mode: the calculator's start (i.e. the previous step's end), so only the new delta is
//     created and objects from earlier steps (under their own run-ids) are left untouched.
func incrementalStepIterationStart(mode config.LoadPatternMode, calculatorStart int) int {
	if mode == config.AppendLoadMode {
		return calculatorStart
	}
	return 0
}

// RunIncrementalCreateJob executes incremental steps using the provided calculator.
func (ex *JobExecutor) RunIncrementalCreateJob(
	ctx context.Context,
	calculator IterationCalculator,
	msFactory *measurements.MeasurementsFactory,
	kubeClientProvider *config.KubeClientProvider,
	embedCfg *fileutils.EmbedConfiguration,
	measurementsJobName string,
	metricsScraper metrics.Scraper,
	configSpec config.Spec,
) ([]error, []prometheus.Job) {

	current := 0
	stepDelay := ex.IncrementalLoad.StepDelay
	mode := ex.incrementalMode()
	var allErrs []error
	var stepJobs []prometheus.Job
	stepNumber := 0

	originalUUID := ex.uuid
	originalRunID := ex.runid
	originalIterations := ex.JobIterations

	log.Infof("Running incremental load in %q mode", mode)

	for {
		start, end, done := calculator.Next(current)
		if done {
			log.Infof("Incremental creation completed")
			// Restore original UUID and run_id
			ex.uuid = originalUUID
			ex.runid = originalRunID
			ex.JobIterations = originalIterations
			configSpec.GlobalConfig.UUID = originalUUID
			return allErrs, stepJobs
		}

		stepNumber++
		iterationStart := incrementalStepIterationStart(mode, start)
		log.Infof("Running incremental step %d: creating iterations %d through %d", stepNumber, iterationStart, end-1)

		// Generate unique step-specific run_id for measurements and incremental load marker
		stepRunID := uuid.New().String()
		ex.runid = stepRunID
		log.Infof("Incremental Load UUID: %s (UUID: %s), Run_ID: %s", stepRunID, originalUUID, stepRunID)
		ex.JobIterations = end

		// create measurements specific for this incremental step using benchmark UUID and run_id
		labelSelector := fmt.Sprintf("%s=%s,%s=%s", config.KubeBurnerLabelRunID, stepRunID, config.KubeBurnerLabelUUID, originalUUID)

		// create step-specific metadata with incrementalLoadUUID marker
		stepMetadata := make(map[string]any)
		for k, v := range metricsScraper.SummaryMetadata {
			stepMetadata[k] = v
		}
		stepMetadata["incrementalLoadUUID"] = stepRunID

		// create step-specific measurements factory with incrementalLoadUUID in metadata
		stepMsFactory := measurements.NewMeasurementsFactory(configSpec, stepMetadata, nil)
		msInstance := stepMsFactory.NewMeasurements(&ex.Job, kubeClientProvider, embedCfg, labelSelector)
		msInstance.Start()

		stepStart := time.Now().UTC()

		if errs := ex.RunCreateJob(ctx, iterationStart, end); len(errs) > 0 {
			allErrs = append(allErrs, errs...)
			if err := msInstance.Stop(); err != nil {
				allErrs = append(allErrs, err)
			}
			return allErrs, stepJobs
		}

		if ex.VerifyObjects {
			// In recreate mode iterationStart=0, so this is the full cumulative total (end).
			// In append mode iterationStart>0, so this is just the new delta (end - iterationStart).
			expectedIterations := end - iterationStart
			if !ex.Verify(ctx, &expectedIterations, iterationStart) {
				err := errors.New("object verification failed at total iterations: " + fmt.Sprint(end))
				if ex.ErrorOnVerify {
					allErrs = append(allErrs, err)
				}
				log.Error(err.Error())
				return allErrs, stepJobs
			}
		}

		// Health check
		if script := ex.IncrementalLoad.HealthCheckScript; script != "" {
			out, errOut, err := util.RunShellCmd(script, ex.embedCfg)
			if out != nil {
				log.Debugf("Health check script stdout: %s", out.String())
			}
			if errOut != nil {
				log.Debugf("Health check script stderr: %s", errOut.String())
			}
			if err != nil {
				stderr := ""
				if errOut != nil {
					stderr = errOut.String()
				}
				allErrs = append(allErrs, fmt.Errorf("health check script failed: %v; stderr: %s", err, stderr))
				if err := msInstance.Stop(); err != nil {
					allErrs = append(allErrs, err)
				}
				return allErrs, stepJobs
			}
			log.Info("Cluster health check script succeeded, proceeding to next step")
		} else {
			util.ClusterHealthCheck(ex.clientSet)
			log.Info("Proceeding to the next step")
		}

		// stop measurements for this step and index them
		if err := msInstance.Stop(); err != nil {
			allErrs = append(allErrs, err)
		}
		if !ex.SkipIndexing && len(metricsScraper.IndexerList) > 0 {
			localIndexers, remoteIndexers := splitIndexersByType(configSpec, metricsScraper.IndexerList)
			if len(localIndexers) > 0 {
				msInstance.Index(measurementsJobName, localIndexers)
			}
			if len(remoteIndexers) > 0 {
				msInstance.Index(measurementsJobName, remoteIndexers)
			}
		}

		stepEnd := time.Now().UTC()
		workJob := ex.newScrapeJob(stepStart, WithEnd(stepEnd), WithIncrementalUUID(stepRunID))
		scrapeAndAppendStepJob(ex, &stepJobs, workJob, stepMetadata, metricsScraper, end)

		if mode == config.AppendLoadMode {
			log.Debugf("Append mode: skipping inter-step garbage collection for job %s", ex.Name)
		} else {
			log.Infof("Running garbage collection for job %s (uuid=%s) after incremental step", ex.Name, ex.uuid)
			gcStart := time.Now().UTC()
			ex.gc(ctx, nil)
			gcEnd := time.Now().UTC()

			if configSpec.GlobalConfig.GCMetrics {
				gcJob := ex.newScrapeJob(gcStart, WithEnd(gcEnd), WithIncrementalUUID(stepRunID), WithGCJob())
				scrapeAndAppendStepJob(ex, &stepJobs, gcJob, stepMetadata, metricsScraper, end)
			}
		}

		if stepDelay > 0 {
			log.Infof("Sleeping %v before next step", stepDelay)
			time.Sleep(stepDelay)
		}

		current = end
	}
}

// scrapeAndAppendStepJob preserves the result of per-step scraping in the job list.
// prometheus.Job is a value type, so appending before scrapeStepMetrics would retain
// a copy with MetricsScraped set to false and cause a second summary and scrape later.
func scrapeAndAppendStepJob(ex *JobExecutor, stepJobs *[]prometheus.Job, job prometheus.Job, stepMetadata map[string]any, metricsScraper metrics.Scraper, iterations int) {
	scrapeStepMetrics(ex, &job, stepMetadata, metricsScraper, iterations)
	*stepJobs = append(*stepJobs, job)
}

// scrapeStepMetrics handles per-step prometheus scraping and jobSummary indexing.
func scrapeStepMetrics(ex *JobExecutor, job *prometheus.Job, stepMetadata map[string]any, metricsScraper metrics.Scraper, iterations int) {
	if !ex.IncrementalLoad.ScrapeMetricsPerStep {
		return
	}

	if len(metricsScraper.PrometheusClients) > 0 {
		scrapeOK := true
		log.Infof("Scraping prometheus metrics for incremental step (total iterations=%d)", iterations)
		for _, prometheusClient := range metricsScraper.PrometheusClients {
			if err := prometheusClient.ScrapeJobsMetrics(*job); err != nil {
				scrapeOK = false
				log.Warnf("Error scraping metrics for incremental step: %v", err)
			}
		}
		job.MetricsScraped = scrapeOK
	}

	if !ex.SkipIndexing {
		elapsedTime := job.End.Sub(job.Start).Round(time.Second).Seconds()
		stepSummary := JobSummary{
			UUID:                job.UUID,
			IncrementalLoadUUID: job.IncrementalLoadUUID,
			Timestamp:           job.Start,
			EndTimestamp:        job.End,
			ElapsedTime:         elapsedTime,
			JobConfig:           job.JobConfig,
			Metadata:            stepMetadata,
			Passed:              true,
			Version:             fmt.Sprintf("%v@%v", version.Version, version.GitCommit),
			MetricName:          jobSummaryMetric,
		}
		for _, indexer := range metricsScraper.IndexerList {
			IndexJobSummary([]JobSummary{stepSummary}, indexer)
		}
	}
}

// splitIndexersByType splits the configured indexers into local and remote maps.
func splitIndexersByType(configSpec config.Spec, indexerList map[string]indexers.Indexer) (map[string]indexers.Indexer, map[string]indexers.Indexer) {
	localIndexers := make(map[string]indexers.Indexer)
	remoteIndexers := make(map[string]indexers.Indexer)
	// Build sets of local and remote aliases from configuration
	for i, endpoint := range configSpec.MetricsEndpoints {
		alias := endpoint.Alias
		if alias == "" {
			alias = fmt.Sprintf("indexer-%d", i)
		}
		if indexer, exists := indexerList[alias]; exists {
			if util.IsLocalIndexer(endpoint.Type) {
				localIndexers["collected-metrics"] = indexer
			} else {
				remoteIndexers[alias] = indexer
			}
		}
	}
	return localIndexers, remoteIndexers
}
