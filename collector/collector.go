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
	"context"
	"errors"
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

	"github.com/prometheus/graphite_exporter/reader"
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
	pickleCh           chan []reader.PickledPoint
	strictMatch        bool
	logger             *slog.Logger
	droppedSamples     prometheus.Counter
	tagParseFailures   prometheus.Counter
	pickleFailures     prometheus.Counter
	pickleFrameErrors  prometheus.Counter
	lastProcessed      prometheus.Gauge
	sampleExpiryMetric prometheus.Gauge
	sampleExpiry       time.Duration
}

func NewGraphiteCollector(logger *slog.Logger, strictMatch bool, sampleExpiry time.Duration) *GraphiteCollector {
	c := &GraphiteCollector{
		sampleCh:    make(chan *graphiteSample),
		lineCh:      make(chan string),
		pickleCh:    make(chan []reader.PickledPoint),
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
		pickleFailures: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "graphite_pickle_decode_failures_total",
				Help: "Total count of pickle frames that could not be decoded",
			}),
		pickleFrameErrors: prometheus.NewCounter(
			prometheus.CounterOpts{
				Name: "graphite_pickle_frame_errors_total",
				Help: "Total count of pickle connections closed because of an empty or oversized frame",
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

// ProcessPickleReader reads Carbon pickle protocol frames from reader until it
// ends. A frame that cannot be decoded is counted and skipped. A broken frame
// header or a frame over the size limit ends the stream, because there is no
// way to find the next frame boundary after it.
func (c *GraphiteCollector) ProcessPickleReader(r io.Reader) {
	for {
		frame, err := reader.ReadPickleFrame(r, reader.MaxPickleFrameSize)
		if err != nil {
			switch {
			case errors.Is(err, io.EOF):
			case errors.Is(err, reader.ErrPickleEmptyFrame), errors.Is(err, reader.ErrPickleFrameTooLarge):
				c.pickleFrameErrors.Inc()
				c.logger.Info("Closing pickle stream", "err", err)
			default:
				// The peer went away mid frame or the connection broke. That
				// is not a protocol error, so it is not counted.
				c.logger.Debug("Pickle stream ended", "err", err)
			}
			return
		}
		points, err := reader.DecodePickle(frame)
		if err != nil {
			c.pickleFailures.Inc()
			c.logger.Info("Invalid pickle frame", "err", err)
			continue
		}
		c.pickleCh <- points
	}
}

func (c *GraphiteCollector) SetMapper(m metricMapper) {
	c.mapper = m
}

func (c *GraphiteCollector) processLines() {
	lineCh, pickleCh := c.lineCh, c.pickleCh
	for lineCh != nil || pickleCh != nil {
		select {
		case line, ok := <-lineCh:
			if !ok {
				lineCh = nil
				continue
			}
			c.processLine(line)
		case points, ok := <-pickleCh:
			if !ok {
				pickleCh = nil
				continue
			}
			for _, p := range points {
				c.processPoint(p)
			}
		}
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

	target, ok := c.resolve(line, originalName)
	if !ok {
		return
	}

	value, err := strconv.ParseFloat(parts[1], 64)
	if err != nil {
		c.logger.Info("Invalid value", "line", line)
		return
	}

	timestamp, err := strconv.ParseFloat(parts[2], 64)
	if err != nil {
		c.logger.Info("Invalid timestamp", "line", line)
		return
	}
	c.emit(originalName, target, value, timestamp)
}

// processPoint handles a data point received over the pickle protocol. The
// path goes through the same tag parsing and mapping as a plaintext line.
func (c *GraphiteCollector) processPoint(p reader.PickledPoint) {
	// The description is only built when someone reads debug logs, because a
	// pickle frame can carry many points.
	var desc string
	if c.logger.Enabled(context.Background(), slog.LevelDebug) {
		desc = fmt.Sprintf("%s %s %s", p.Path,
			strconv.FormatFloat(p.Value, 'g', -1, 64), strconv.FormatFloat(p.Timestamp, 'f', -1, 64))
		c.logger.Debug("Incoming pickle point", "point", desc)
	}

	target, ok := c.resolve(desc, p.Path)
	if !ok {
		return
	}
	c.emit(p.Path, target, p.Value, p.Timestamp)
}

// sampleTarget is the metric name, labels and value scale that the mapping
// assigns to an incoming Graphite path.
type sampleTarget struct {
	name   string
	labels prometheus.Labels
	scale  mapper.MaybeFloat64
}

// resolve parses tags in originalName and applies the mapping. It returns false
// if the mapping says the sample should be dropped. desc is only used for logs.
func (c *GraphiteCollector) resolve(desc, originalName string) (sampleTarget, bool) {
	parsedName, labels, err := c.parseMetricNameAndTags(originalName)
	if err != nil {
		c.logger.Debug("Invalid tags", "line", desc, "err", err.Error())
	}

	mapping, mappingLabels, mappingPresent := c.mapper.GetMapping(parsedName, mapper.MetricTypeGauge)

	// add mapping labels to parsed labels
	maps.Copy(labels, mappingLabels)

	if (mappingPresent && mapping.Action == mapper.ActionTypeDrop) || (!mappingPresent && c.strictMatch) {
		c.logger.Debug("Dropped line", "line", desc)
		c.droppedSamples.Inc()
		return sampleTarget{}, false
	}

	target := sampleTarget{labels: labels}
	if mappingPresent {
		target.name = sanitizeName(mapping.Name)
		target.scale = mapping.Scale
	} else {
		target.name = sanitizeName(parsedName)
	}

	if target.name == "" {
		c.logger.Info("Empty metric name", "line", desc)
		return sampleTarget{}, false
	}
	return target, true
}

func (c *GraphiteCollector) emit(originalName string, target sampleTarget, value, timestamp float64) {
	if target.scale.Set {
		value *= target.scale.Val
	}
	sample := graphiteSample{
		OriginalName: originalName,
		Name:         target.name,
		Value:        value,
		Labels:       target.labels,
		Type:         prometheus.GaugeValue,
		Help:         fmt.Sprintf("Graphite metric %s", target.name),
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
	c.pickleFailures.Collect(ch)
	c.pickleFrameErrors.Collect(ch)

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
		ch <- prometheus.MustNewConstMetric(
			prometheus.NewDesc(sample.Name, sample.Help, []string{}, sample.Labels),
			sample.Type,
			sample.Value,
		)
	}
}

// Describe implements prometheus.Collector but does not yield a description
// for Graphite metrics, allowing inconsistent label sets
func (c GraphiteCollector) Describe(ch chan<- *prometheus.Desc) {
	c.droppedSamples.Describe(ch)
	c.lastProcessed.Describe(ch)
	c.sampleExpiryMetric.Describe(ch)
	c.tagParseFailures.Describe(ch)
	c.pickleFailures.Describe(ch)
	c.pickleFrameErrors.Describe(ch)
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
