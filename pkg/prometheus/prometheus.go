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

package prometheus

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"os"
	"text/template"
	"time"

	"github.com/cloud-bulldozer/go-commons/v2/indexers"
	"github.com/cloud-bulldozer/go-commons/v2/prometheus"
	"github.com/kube-burner/kube-burner/v2/pkg/config"
	"github.com/kube-burner/kube-burner/v2/pkg/util"
	"github.com/kube-burner/kube-burner/v2/pkg/util/fileutils"
	"github.com/prometheus/common/model"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

// NewPrometheusClient creates a prometheus struct instance with the given parameters
func NewPrometheusClient(configSpec config.Spec, url string, auth Auth, step time.Duration, metadata map[string]any, indexer *indexers.Indexer) (*Prometheus, error) {
	var err error
	p := Prometheus{
		Step:       step,
		UUID:       configSpec.GlobalConfig.UUID,
		ConfigSpec: configSpec,
		Endpoint:   url,
		indexer:    indexer,
		metadata:   metadata,
	}
	log.Infof("👽 Initializing prometheus client with URL: %s", url)
	if auth.TokenFile != "" {
		if _, statErr := os.Stat(auth.TokenFile); statErr != nil {
			return nil, fmt.Errorf("token file %s does not exist or is not readable: %w", auth.TokenFile, statErr)
		}
		if auth.Token != "" {
			log.Warn("Both 'token' and 'tokenFile' are set; 'tokenFile' takes precedence")
		}
		log.Infof("Using token file %s for prometheus authentication", auth.TokenFile)
		p.Client, err = prometheus.NewClientWithTokenFile(url, auth.TokenFile, auth.Username, auth.Password, auth.SkipTLSVerify)
	} else {
		p.Client, err = prometheus.NewClient(url, auth.Token, auth.Username, auth.Password, auth.SkipTLSVerify)
	}
	return &p, err
}

// ScrapeJobsMetrics fetches and indexes the configured prometheus expressions
func (p *Prometheus) ScrapeJobsMetrics(jobList ...Job) error {
	if p.indexer == nil {
		log.Info("Indexer not configured, skipping metric scraping")
		return nil
	}
	var renderedQuery bytes.Buffer
	vars := util.EnvToMap()
	for _, eachJob := range jobList {
		jobStart := eachJob.Start
		jobEnd := eachJob.End
		vars["elapsed"] = fmt.Sprintf("%ds", int(jobEnd.Sub(jobStart).Seconds()))
		if eachJob.JobConfig.SkipIndexing {
			log.Infof("Skipping indexing in job: %v", eachJob.JobConfig.Name)
			continue
		}
		for _, metricProfile := range p.MetricProfiles {
			log.Infof("🔍 Collecting prometheus metrics for job %s; endpoint: %v; profile: %v ", eachJob.JobConfig.Name, p.Endpoint, metricProfile.name)
			log.Infof("start: %v; end: %v; metrics closing: %v",
				jobStart.Format(time.RFC3339),
				jobEnd.Format(time.RFC3339),
				eachJob.JobConfig.MetricsClosing)
			for _, metric := range metricProfile.metrics {
				docsToIndex := make(map[string][]any, 2)
				requiresInstant := false
				t, err := template.New("").Parse(metric.Query)
				if err != nil {
					log.Warnf("Error parsing query from metric %s: %v", metric.MetricName, err)
					continue
				}
				renderedQuery.Reset()
				if err := t.Execute(&renderedQuery, vars); err != nil {
					log.Warnf("Error rendering query from metric %s: %v", metric.MetricName, err)
					continue
				}
				query := renderedQuery.String()
				if metric.Instant {
					if metric.CaptureStart {
						docsToIndex[metric.MetricName+"-start"] = append(docsToIndex[metric.MetricName+"-start"], p.runInstantQuery(query, metric.MetricName+"-start", jobStart, eachJob)...)
					}
					docsToIndex[metric.MetricName] = append(docsToIndex[metric.MetricName], p.runInstantQuery(query, metric.MetricName, jobEnd, eachJob)...)
				} else {
					requiresInstant = ((jobEnd.Sub(jobStart).Milliseconds())%(p.Step.Milliseconds()) != 0)
					docsToIndex[metric.MetricName] = append(docsToIndex[metric.MetricName], p.runRangeQuery(query, metric.MetricName, jobStart, jobEnd, eachJob)...)
				}
				if requiresInstant {
					docsToIndex[metric.MetricName] = append(docsToIndex[metric.MetricName], p.runInstantQuery(query, metric.MetricName, jobEnd, eachJob)...)
				}
				if len(docsToIndex) > 0 {
					p.indexDatapoints(docsToIndex)
				} else {
					log.Warnf("No documents to index for metric %s", metric.MetricName)
				}
			}
		}
	}
	return nil
}

// Parse vector parses results for an instant query
func (p *Prometheus) parseVector(metricName, query string, job Job, value model.Value, metrics *[]any) error {
	data, ok := value.(model.Vector)
	if !ok {
		return fmt.Errorf("unsupported result format: %s", value.Type().String())
	}
	for _, vector := range data {
		m := p.createMetric(query, metricName, job, vector.Metric, vector.Value, vector.Timestamp.Time().UTC(), true)
		*metrics = append(*metrics, m)
	}
	return nil
}

// Parse matrix parses results for an non-instant query
func (p *Prometheus) parseMatrix(metricName, query string, job Job, value model.Value, metrics *[]any) error {
	data, ok := value.(model.Matrix)
	if !ok {
		return fmt.Errorf("unsupported result format: %s", value.Type().String())
	}
	for _, matrix := range data {
		for _, val := range matrix.Values {
			m := p.createMetric(query, metricName, job, matrix.Metric, val.Value, val.Timestamp.Time().UTC(), false)
			*metrics = append(*metrics, m)
		}
	}
	return nil
}

// ReadProfile reads, parses and validates metric profile configuration
func (p *Prometheus) ReadProfile(location string, embedCfg *fileutils.EmbedConfiguration) error {
	f, err := fileutils.GetMetricsReader(location, embedCfg)
	if err != nil {
		return fmt.Errorf("error reading metrics profile %s: %s", location, err)
	}
	p.profileName = location
	yamlDec := yaml.NewDecoder(f)
	yamlDec.KnownFields(true)
	metricProfile := metricProfile{
		name: location,
	}
	if err = yamlDec.Decode(&metricProfile.metrics); err != nil {
		return fmt.Errorf("error decoding metrics profile %s: %s", location, err)
	}
	for i, md := range metricProfile.metrics {
		if md.Query == "" {
			return fmt.Errorf("query not defined in query number %d", i+1)
		}
		if md.MetricName == "" {
			return fmt.Errorf("metricName not defined in query number %d", i+1)
		}
	}
	p.MetricProfiles = append(p.MetricProfiles, metricProfile)
	return nil
}

// Create metric creates metric to be indexed
func (p *Prometheus) createMetric(query, metricName string, job Job, labels model.Metric, value model.SampleValue, timestamp time.Time, isInstant bool) metric {
	metadata := map[string]any{}
	maps.Copy(metadata, p.metadata)
	if job.IncrementalLoadUUID != "" {
		metadata["incrementalLoadUUID"] = job.IncrementalLoadUUID
	}
	m := metric{
		Labels:     make(map[string]string),
		UUID:       p.UUID,
		Query:      query,
		MetricName: metricName,
		Timestamp:  timestamp,
		JobName:    job.JobConfig.Name,
		Metadata:   metadata,
	}
	for k, v := range labels {
		if k != model.MetricNameLabel {
			m.Labels[string(k)] = string(v)
		}
	}
	if math.IsNaN(float64(value)) {
		m.Value = 0
	} else {
		m.Value = float64(value)
	}
	if job.JobConfig.ChurnStart != nil && job.JobConfig.ChurnEnd != nil {
		if !isInstant && timestamp.After(*job.JobConfig.ChurnStart) && timestamp.Before(*job.JobConfig.ChurnEnd) {
			m.ChurnMetric = true
		}
	}
	if !isInstant && job.JobConfig.GroupWindows != nil {
		for _, gw := range *job.JobConfig.GroupWindows {
			if !timestamp.Before(gw.Start) && !timestamp.After(gw.End) {
				metadata["groupId"] = gw.ID
				break
			}
		}
	}
	return m
}

// runInstantQuery function to run an instant query
func (p *Prometheus) runInstantQuery(query, metricName string, timestamp time.Time, job Job) []any {
	var v model.Value
	var err error
	var datapoints []any
	log.Debugf("Instant query: %s", query)
	if v, err = p.Client.Query(query, timestamp); err != nil {
		log.Warnf("Error found with query %s: %s", query, err)
		return []any{}
	}
	if err = p.parseVector(metricName, query, job, v, &datapoints); err != nil {
		log.Warnf("Error found parsing result from query %s: %s", query, err)
	}
	if len(datapoints) == 0 {
		log.Warnf("No datapoints returned from metric %s for job %s at %s with query %q", metricName, job.JobConfig.Name, timestamp.Format(time.RFC3339), query)
	}
	return datapoints
}

// runRangeQuery function to run a range query
func (p *Prometheus) runRangeQuery(query, metricName string, jobStart, jobEnd time.Time, job Job) []any {
	var v model.Value
	var err error
	var datapoints []any
	log.Debugf("Range query: %s", query)
	v, err = p.Client.QueryRange(query, jobStart, jobEnd, p.Step)
	if err != nil {
		log.Warnf("Error found with query %s: %s", query, err)
		return []any{}
	}
	if err = p.parseMatrix(metricName, query, job, v, &datapoints); err != nil {
		log.Warnf("Error found parsing result from query %s: %s", query, err)
	}
	if len(datapoints) == 0 {
		log.Warnf("No datapoints returned from metric %s for job %s in range %s - %s with query %q", metricName, job.JobConfig.Name, jobStart.Format(time.RFC3339), jobEnd.Format(time.RFC3339), query)
	}
	return datapoints
}

// Indexes datapoints to a specified indexer.
func (p *Prometheus) indexDatapoints(docsToIndex map[string][]any) {
	for metricName, docs := range docsToIndex {
		log.Infof("Indexing [%d] documents from metric %s", len(docs), metricName)
		resp, err := (*p.indexer).Index(docs, indexers.IndexingOpts{MetricName: metricName})
		if err != nil {
			log.Error(err.Error())
		} else {
			log.Debug(resp)
		}
	}
}
