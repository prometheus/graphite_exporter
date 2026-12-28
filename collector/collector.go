// Copyright 2021 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package collector

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/statsd_exporter/pkg/mapper"
)

func isValidMetricChar(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') || r == '_' || r == ':'
}

// sanitizeName replaces every character that is not valid in a metric name
// with '_'. It does not allocate unless an invalid character is found.
func sanitizeName(s string) string {
	for i := 0; i < len(s); i++ {
		if !isValidMetricChar(rune(s[i])) {
			return sanitizeNameSlow(s, i)
		}
	}
	return s
}

func sanitizeNameSlow(s string, firstInvalid int) string {
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:firstInvalid])
	for _, r := range s[firstInvalid:] {
		if isValidMetricChar(r) {
			b.WriteByte(byte(r))
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

type GraphiteCollector struct {
	samples            map[string]*graphiteSample
	mu                 *sync.Mutex
	mapper             metricMapper
	sampleCh           chan *graphiteSample
	lineCh             chan string
	strictMatch        bool
	logger             *slog.Logger
	droppedSamples     prometheus.Counter
	tagParseFailures   prometheus.Counter
	lastProcessed      prometheus.Gauge
	sampleExpiryMetric prometheus.Gauge
	sampleExpiry       time.Duration
}

func NewGraphiteCollector(logger *slog.Logger, strictMatch bool, sampleExpiry time.Duration) *GraphiteCollector {
	c := &GraphiteCollector{
		sampleCh:    make(chan *graphiteSample),
		lineCh:      make(chan string),
		mu:          &sync.Mutex{},
		samples:     map[string]*graphiteSample{},
		strictMatch: strictMatch,
		logger:      logger,
		droppedSamples: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "graphite_dropped_samples_total",
				Help: "Total count of samples dropped due to mapping configuration",
			}),
		tagParseFailures: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "graphite_tag_parse_failures",
				Help: "Total count of samples with invalid tags",
			}),
		lastProcessed: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "graphite_last_processed_timestamp_seconds",
				Help: "Unix timestamp of the last processed graphite metric.",
			},
		),
		sampleExpiry: sampleExpiry,
		sampleExpiryMetric: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "graphite_sample_expiry_seconds",
				Help: "How long in seconds a metric sample is valid for.",
			},
		),
	}
	c.sampleExpiryMetric.Set(sampleExpiry.Seconds())
	go c.processSamples()
	go c.processLines()
	return c
}

func (c *GraphiteCollector) ProcessReader(reader io.Reader) {
	lineScanner := bufio.NewScanner(reader)
	for {
		if ok := lineScanner.Scan(); !ok {
			break
		}
		c.lineCh <- lineScanner.Text()
	}
}

func (c *GraphiteCollector) SetMapper(m metricMapper) {
	c.mapper = m
}

func (c *GraphiteCollector) processLines() {
	for line := range c.lineCh {
		c.processLine(line)
	}
}

func (c *GraphiteCollector) parseMetricNameAndTags(name string) (string, prometheus.Labels, error) {
	var err error

	labels := make(prometheus.Labels)

	parts := strings.Split(name, ";")
	parsedName := parts[0]

	tags := parts[1:]
	for _, tag := range tags {
		kv := strings.SplitN(tag, "=", 2)
		if len(kv) != 2 {
			// don't add this tag, continue processing tags but return an error
			c.tagParseFailures.Inc()
			err = fmt.Errorf("error parsing tag %s", tag)
			continue
		}

		// Empty and "__"-prefixed names make NewDesc fail, which panics in Collect.
		k := sanitizeName(kv[0])
		if k == "" || strings.HasPrefix(k, "__") {
			c.tagParseFailures.Inc()
			err = fmt.Errorf("error parsing tag %s", tag)
			continue
		}
		if !utf8.ValidString(kv[1]) {
			c.tagParseFailures.Inc()
			err = fmt.Errorf("error parsing tag %s", tag)
			continue
		}
		if _, ok := labels[k]; ok {
			c.tagParseFailures.Inc()
			err = fmt.Errorf("duplicate tag %s", tag)
			continue
		}
		labels[k] = kv[1]
	}

	return parsedName, labels, err
}

func (c *GraphiteCollector) processLine(line string) {
	line = strings.TrimSpace(line)
	c.logger.Debug("Incoming line", "line", line)

	parts := strings.Split(line, " ")
	if len(parts) != 3 {
		c.logger.Info("Invalid part count", "parts", len(parts), "line", line)
		return
	}

	originalName := parts[0]

	parsedName, labels, err := c.parseMetricNameAndTags(originalName)
	if err != nil {
		c.logger.Debug("Invalid tags", "line", line, "err", err.Error())
	}

	mapping, mappingLabels, mappingPresent := c.mapper.GetMapping(parsedName, mapper.MetricTypeGauge)

	// add mapping labels to parsed labels
	maps.Copy(labels, mappingLabels)

	if (mappingPresent && mapping.Action == mapper.ActionTypeDrop) || (!mappingPresent && c.strictMatch) {
		c.logger.Debug("Dropped line", "line", line)
		c.droppedSamples.Inc()
		return
	}

	var name string
	if mappingPresent {
		name = sanitizeName(mapping.Name)
	} else {
		name = sanitizeName(parsedName)
	}

	if name == "" {
		c.logger.Info("Empty metric name", "line", line)
		return
	}

	value, err := strconv.ParseFloat(parts[1], 64)
	if err != nil {
		c.logger.Info("Invalid value", "line", line)
		return
	}
	if mappingPresent && mapping.Scale.Set {
		value *= mapping.Scale.Val
	}

	timestamp, err := strconv.ParseFloat(parts[2], 64)
	if err != nil {
		c.logger.Info("Invalid timestamp", "line", line)
		return
	}
	sample := graphiteSample{
		OriginalName: originalName,
		Name:         name,
		Value:        value,
		Labels:       labels,
		Type:         prometheus.GaugeValue,
		Help:         fmt.Sprintf("Graphite metric %s", name),
		Timestamp:    time.Unix(int64(timestamp), int64(math.Mod(timestamp, 1.0)*1e9)),
	}
	c.logger.Debug("Processing sample", "sample", sample)
	c.lastProcessed.Set(float64(time.Now().UnixNano()) / 1e9)
	c.sampleCh <- &sample
}

func (c *GraphiteCollector) processSamples() {
	ticker := time.NewTicker(time.Minute).C

	for {
		select {
		case sample, ok := <-c.sampleCh:
			if sample == nil || !ok {
				return
			}
			c.mu.Lock()
			c.samples[sample.OriginalName] = sample
			c.mu.Unlock()
		case <-ticker:
			// Garbage collect expired samples.
			ageLimit := time.Now().Add(-c.sampleExpiry)
			c.mu.Lock()
			for k, sample := range c.samples {
				if ageLimit.After(sample.Timestamp) {
					delete(c.samples, k)
				}
			}
			c.mu.Unlock()
		}
	}
}

// Collect implements prometheus.Collector.
func (c GraphiteCollector) Collect(ch chan<- prometheus.Metric) {
	c.droppedSamples.Collect(ch)
	c.lastProcessed.Collect(ch)
	c.sampleExpiryMetric.Collect(ch)
	c.tagParseFailures.Collect(ch)

	c.mu.Lock()
	samples := make([]*graphiteSample, 0, len(c.samples))
	for _, sample := range c.samples {
		samples = append(samples, sample)
	}
	c.mu.Unlock()

	ageLimit := time.Now().Add(-c.sampleExpiry)
	for _, sample := range samples {
		if ageLimit.After(sample.Timestamp) {
			continue
		}
		desc := prometheus.NewDesc(sample.Name, sample.Help, []string{}, sample.Labels)
		if desc == nil {
			c.droppedSamples.Inc()
			c.logger.Warn("Skipping sample with invalid metric name", "name", sample.Name)
			continue
		}
		metric, err := prometheus.NewConstMetric(desc, sample.Type, sample.Value)
		if err != nil {
			c.droppedSamples.Inc()
			c.logger.Warn("Skipping sample due to invalid metric", "name", sample.Name, "err", err)
			continue
		}
		ch <- metric
	}
}

// Describe implements prometheus.Collector but does not yield a description
// for Graphite metrics, allowing inconsistent label sets
func (c GraphiteCollector) Describe(ch chan<- *prometheus.Desc) {
	c.droppedSamples.Describe(ch)
	c.lastProcessed.Describe(ch)
	c.sampleExpiryMetric.Describe(ch)
	c.tagParseFailures.Describe(ch)
}

type graphiteSample struct {
	OriginalName string
	Name         string
	Labels       prometheus.Labels
	Help         string
	Value        float64
	Type         prometheus.ValueType
	Timestamp    time.Time
}

func (s graphiteSample) String() string {
	return fmt.Sprintf("%#v", s)
}

type metricMapper interface {
	GetMapping(string, mapper.MetricType) (*mapper.MetricMapping, prometheus.Labels, bool)
	InitFromFile(string) error
}
