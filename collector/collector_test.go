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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/statsd_exporter/pkg/mapper"
	"github.com/stretchr/testify/assert"
)

func TestParseNameAndTags(t *testing.T) {
	logger := promslog.NewNopLogger()
	c := NewGraphiteCollector(logger, false, 5*time.Minute)
	type testCase struct {
		line       string
		parsedName string
		labels     prometheus.Labels
		willError  bool
	}

	testCases := map[string]testCase{
		"good tags": {
			line:       "my_simple_metric_with_tags;tag1=value1;tag2=value2",
			parsedName: "my_simple_metric_with_tags",
			labels: prometheus.Labels{
				"tag1": "value1",
				"tag2": "value2",
			},
		},
		"no tag value": {
			line:       "my_simple_metric_with_bad_tags;tag1=value3;tag2",
			parsedName: "my_simple_metric_with_bad_tags",
			labels: prometheus.Labels{
				"tag1": "value3",
			},
			willError: true,
		},
		"empty tag name": {
			line:       "metric;=value1;tag2=value2",
			parsedName: "metric",
			labels: prometheus.Labels{
				"tag2": "value2",
			},
			willError: true,
		},
		"reserved tag name": {
			line:       "metric;__name__=value1;tag2=value2",
			parsedName: "metric",
			labels: prometheus.Labels{
				"tag2": "value2",
			},
			willError: true,
		},
		"invalid characters in tag name": {
			line:       "metric;tag-1=value1",
			parsedName: "metric",
			labels: prometheus.Labels{
				"tag_1": "value1",
			},
		},
		"invalid UTF-8 tag value": {
			line:       "metric;tag1=\xff;tag2=value2",
			parsedName: "metric",
			labels: prometheus.Labels{
				"tag2": "value2",
			},
			willError: true,
		},
		"duplicate tag name after sanitising": {
			line:       "metric;a-b=1;a_b=2",
			parsedName: "metric",
			labels: prometheus.Labels{
				"a_b": "1",
			},
			willError: true,
		},
		"no tag value in middle": {
			line:       "my_simple_metric_with_bad_tags;tag1=value3;tag2;tag3=value4",
			parsedName: "my_simple_metric_with_bad_tags",
			labels: prometheus.Labels{
				"tag1": "value3",
				"tag3": "value4",
			},
			willError: true,
		},
	}

	for name, testCase := range testCases {
		t.Run(name, func(t *testing.T) {
			before := testutil.ToFloat64(c.tagParseFailures)
			n, parsedLabels, err := c.parseMetricNameAndTags(testCase.line)
			if testCase.willError {
				assert.Error(t, err, "Expected error parsing %s", testCase.line)
				assert.Greater(t, testutil.ToFloat64(c.tagParseFailures), before)
			} else {
				assert.NoError(t, err, "Got unexpected error parsing %s", testCase.line)
				assert.Equal(t, before, testutil.ToFloat64(c.tagParseFailures))
			}
			assert.Equal(t, testCase.parsedName, n)
			assert.Equal(t, testCase.labels, parsedLabels)
		})
	}
}

func TestProcessLine(t *testing.T) {
	type testCase struct {
		line           string
		name           string
		mappingLabels  prometheus.Labels
		sampleLabels   prometheus.Labels
		value          float64
		mappingPresent bool
		willFail       bool
		action         mapper.ActionType
		strict         bool
		scale          mapper.MaybeFloat64
	}

	testCases := map[string]testCase{
		"simple metric": {
			line: "my.simple.metric 9001 1534620625",
			name: "my_simple_metric",
			mappingLabels: prometheus.Labels{
				"foo":  "bar",
				"zip":  "zot",
				"name": "alabel",
			},
			sampleLabels: prometheus.Labels{
				"foo":  "bar",
				"zip":  "zot",
				"name": "alabel",
			},
			mappingPresent: true,
			value:          float64(9001),
		},
		"existing metric with different labels is accepted": {
			line: "my.simple.metric.baz 9002 1534620625",
			name: "my_simple_metric",
			mappingLabels: prometheus.Labels{
				"baz": "bat",
			},
			sampleLabels: prometheus.Labels{
				"baz": "bat",
			},
			mappingPresent: true,
			value:          float64(9002),
			willFail:       false,
		},
		"mapped metric": {
			line: "my.simple.metric.new.baz 9002 1534620625",
			name: "my_simple_metric_new",
			mappingLabels: prometheus.Labels{
				"baz": "bat",
			},
			sampleLabels: prometheus.Labels{
				"baz": "bat",
			},
			mappingPresent: true,
			value:          float64(9002),
		},
		"no mapping metric": {
			line:           "my.nomap.metric 9001 1534620625",
			name:           "my_nomap_metric",
			value:          float64(9001),
			sampleLabels:   prometheus.Labels{},
			mappingPresent: false,
		},
		"no mapping metric with no value": {
			line:     "my.nomap.metric.novalue 9001 ",
			name:     "my_nomap_metric_novalue",
			value:    float64(9001),
			willFail: true,
		},
		"mapping type drop": {
			line:           "my.mapped.metric.drop 55 1534620625",
			name:           "my_mapped_metric_drop",
			mappingPresent: true,
			willFail:       true,
			action:         mapper.ActionTypeDrop,
		},
		"strict mapped metric": {
			line:           "my.mapped.strict.metric 55 1534620625",
			name:           "my_mapped_strict_metric",
			value:          float64(55),
			mappingPresent: true,
			mappingLabels:  prometheus.Labels{},
			sampleLabels:   prometheus.Labels{},
			willFail:       false,
			strict:         true,
		},
		"strict unmapped metric will drop": {
			line:           "my.mapped.strict.metric.drop 55 1534620625",
			name:           "my_mapped_strict_metric_drop",
			mappingPresent: false,
			willFail:       true,
			strict:         true,
		},
		"unmapped metric with tags": {
			line: "my.simple.metric.with.tags;tag1=value1;tag2=value2 9002 1534620625",
			name: "my_simple_metric_with_tags",
			sampleLabels: prometheus.Labels{
				"tag1": "value1",
				"tag2": "value2",
			},
			mappingPresent: false,
			value:          float64(9002),
		},
		"unmapped metric with different tag values": {
			// same tags, different values, should parse
			line: "my.simple.metric.with.tags;tag1=value3;tag2=value4 9002 1534620625",
			name: "my_simple_metric_with_tags",
			sampleLabels: prometheus.Labels{
				"tag1": "value3",
				"tag2": "value4",
			},
			mappingPresent: false,
			value:          float64(9002),
		},
		"mapping labels added to tags": {
			// labels in mapping should be added to sample labels
			line: "my.mapped.metric.with.tags;tag1=value3;tag2=value4 9003 1534620625",
			name: "my_mapped_metric_with_tags",
			mappingLabels: prometheus.Labels{
				"foobar": "baz",
			},
			sampleLabels: prometheus.Labels{
				"tag1":   "value3",
				"tag2":   "value4",
				"foobar": "baz",
			},
			mappingPresent: true,
			value:          float64(9003),
		},
		"empty metric name is dropped": {
			line:     ";a=b 1 1700000000",
			willFail: true,
		},
		"scaled metric": {
			line: "my.scaled.metric 9001 1534620625",
			name: "my_scaled_metric",
			scale: mapper.MaybeFloat64{
				Set: true,
				Val: 1024,
			},
			sampleLabels:   prometheus.Labels{},
			mappingPresent: true,
			value:          float64(9001) * 1024,
		},
	}

	c := NewGraphiteCollector(promslog.NewNopLogger(), false, 5*time.Minute)

	for _, testCase := range testCases {
		if testCase.mappingPresent {
			c.mapper = &mockMapper{
				name:    testCase.name,
				labels:  testCase.mappingLabels,
				action:  testCase.action,
				present: testCase.mappingPresent,
				scale:   testCase.scale,
			}
		} else {
			c.mapper = &mockMapper{
				present: testCase.mappingPresent,
			}
		}

		c.strictMatch = testCase.strict
		c.processLine(testCase.line)
	}

	c.sampleCh <- nil
	for name, k := range testCases {
		t.Run(name, func(t *testing.T) {
			originalName, _, _ := strings.Cut(k.line, " ")
			sample := c.samples[originalName]
			if k.willFail {
				assert.Nil(t, sample, "Found %s", k.name)
			} else {
				if assert.NotNil(t, sample, "Missing %s", k.name) {
					assert.Equal(t, k.name, sample.Name)
					assert.Equal(t, k.sampleLabels, sample.Labels)
					assert.Equal(t, k.value, sample.Value)
				}
			}
		})
	}
}

func TestProcessLineHonorLabels(t *testing.T) {
	config := `
mappings:
- match: "app.*.requests"
  name: "app_requests"
  labels:
    env: "default"
    job: "${1}"
- match: "tool.*.requests"
  name: "tool_requests"
  honor_labels: true
  labels:
    env: "default"
    job: "${1}"
`
	m := &mapper.MetricMapper{}
	if err := m.InitFromYAMLString(config); err != nil {
		t.Fatal(err)
	}

	c := NewGraphiteCollector(promslog.NewNopLogger(), false, 5*time.Minute)
	c.SetMapper(m)

	lines := []string{
		"app.web.requests;env=prod 1 1534620625",
		"tool.web.requests;env=prod 2 1534620625",
		"tool.api.requests 3 1534620625",
	}
	for _, line := range lines {
		c.processLine(line)
	}
	c.sampleCh <- nil

	expected := map[string]prometheus.Labels{
		"app.web.requests;env=prod":  {"env": "default", "job": "web"},
		"tool.web.requests;env=prod": {"env": "prod", "job": "web"},
		"tool.api.requests":          {"env": "default", "job": "api"},
	}
	for name, labels := range expected {
		sample := c.samples[name]
		if assert.NotNil(t, sample, "Missing %s", name) {
			assert.Equal(t, labels, sample.Labels, name)
		}
	}
}

// Lines that used to make NewDesc fail must neither panic in Collect nor
// make Gather return an error.
func TestProcessLineInvalidTagsScrape(t *testing.T) {
	c := NewGraphiteCollector(promslog.NewNopLogger(), false, 5*time.Minute)
	c.mapper = &mockMapper{present: false}

	// Not a pedantic registry: Describe intentionally yields no descriptors for
	// Graphite samples, which the pedantic checks would flag as unregistered.
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)

	now := time.Now().Unix()
	lines := []struct {
		line         string
		tagFailures  float64
		wantExported bool
	}{
		{line: fmt.Sprintf("foo0;=x %d %d", 1, now), tagFailures: 1, wantExported: true},
		{line: fmt.Sprintf("foo1;__name__=x %d %d", 1, now), tagFailures: 1, wantExported: true},
		{line: fmt.Sprintf("foo2;a=\xff %d %d", 1, now), tagFailures: 1, wantExported: true},
		{line: fmt.Sprintf("foo3;a-b=1;a_b=2 %d %d", 1, now), tagFailures: 1, wantExported: true},
		{line: fmt.Sprintf(";a=b %d %d", 1, now), wantExported: false},
	}

	var wantFailures float64
	var wantExported int
	for _, l := range lines {
		assert.NotPanics(t, func() { c.processLine(l.line) }, l.line)
		wantFailures += l.tagFailures
		if l.wantExported {
			wantExported++
		}
	}
	// Flush: processSamples handles messages in order, so every sample sent
	// above is stored before it sees nil.
	c.sampleCh <- nil

	c.mu.Lock()
	stored := len(c.samples)
	c.mu.Unlock()
	assert.Equal(t, wantExported, stored, "empty-name line must not be stored")

	assert.NotPanics(t, func() {
		mfs, err := reg.Gather()
		assert.NoError(t, err)
		var series int
		for _, mf := range mfs {
			if strings.HasPrefix(mf.GetName(), "foo") {
				series += len(mf.GetMetric())
			}
		}
		assert.Equal(t, wantExported, series)
	})
	assert.Equal(t, wantFailures, testutil.ToFloat64(c.tagParseFailures))
	assert.Equal(t, float64(0), testutil.ToFloat64(c.droppedSamples))
}
