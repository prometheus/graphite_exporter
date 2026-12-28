// Copyright 2026 The Prometheus Authors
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
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/statsd_exporter/pkg/mapper"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/graphite_exporter/reader"
)

// Generated with CPython 3:
//
//	N = 0x11111111
//	pickle.dumps([("pickle.requests.get", (N, 7)), ("pickle.tagged;dc=eu", (N, 2.5)),
//	              ("pickle.scaled.kb", (N, 3)), ("pickle.ignored.x", (N, 1))], protocol=2).hex()
//
// The timestamp N is a placeholder that the test patches to the current time.
const pickledSamples = "80025d71002858130000007069636b6c652e72657175657374732e67657471014a111111114b0786710286710358130000007069636b6c652e7461676765643b64633d657571044a1111111147400400000000000086710586710658100000007069636b6c652e7363616c65642e6b6271074a111111114b0386710886710958100000007069636b6c652e69676e6f7265642e78710a4a111111114b0186710b86710c652e"

func frame(payload []byte) []byte {
	out := make([]byte, 4, 4+len(payload))
	binary.BigEndian.PutUint32(out, uint32(len(payload)))
	return append(out, payload...)
}

// pickledAt returns the sample pickle with every timestamp set to ts.
func pickledAt(t *testing.T, ts uint32) []byte {
	t.Helper()
	raw, err := hex.DecodeString(pickledSamples)
	require.NoError(t, err)
	var le [4]byte
	binary.LittleEndian.PutUint32(le[:], ts)
	return bytes.ReplaceAll(raw, []byte{0x11, 0x11, 0x11, 0x11}, le[:])
}

func newPickleCollector(t *testing.T, strict bool) *GraphiteCollector {
	t.Helper()
	m := &mapper.MetricMapper{}
	require.NoError(t, m.InitFromYAMLString(`
mappings:
- match: pickle.requests.*
  name: pickle_requests_total
  labels:
    method: $1
- match: pickle.scaled.kb
  name: pickle_scaled_bytes
  scale: 1024
- match: pickle.ignored.*
  name: pickle_ignored
  action: drop
`))
	c := NewGraphiteCollector(promslog.NewNopLogger(), strict, 5*time.Minute)
	c.SetMapper(m)
	return c
}

func waitForSamples(t *testing.T, c *GraphiteCollector, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.samples) >= n
	}, 5*time.Second, 10*time.Millisecond)
}

func TestPickleEndToEnd(t *testing.T) {
	c := newPickleCollector(t, false)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		c.ProcessPickleReader(conn)
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	// Send one frame in two writes to check that reassembly works.
	data := frame(pickledAt(t, uint32(time.Now().Unix())))
	_, err = conn.Write(data[:10])
	require.NoError(t, err)
	_, err = conn.Write(data[10:])
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	waitForSamples(t, c, 3)

	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(c))
	require.NoError(t, testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP graphite_dropped_samples_total Total count of samples dropped due to mapping configuration
# TYPE graphite_dropped_samples_total counter
graphite_dropped_samples_total 1
# HELP pickle_requests_total Graphite metric pickle_requests_total
# TYPE pickle_requests_total gauge
pickle_requests_total{method="get"} 7
# HELP pickle_scaled_bytes Graphite metric pickle_scaled_bytes
# TYPE pickle_scaled_bytes gauge
pickle_scaled_bytes 3072
# HELP pickle_tagged Graphite metric pickle_tagged
# TYPE pickle_tagged gauge
pickle_tagged{dc="eu"} 2.5
`), "graphite_dropped_samples_total", "pickle_requests_total", "pickle_scaled_bytes", "pickle_tagged"))
}

func TestPickleStrictMatchDropsUnmapped(t *testing.T) {
	c := newPickleCollector(t, true)
	c.ProcessPickleReader(bytes.NewReader(frame(pickledAt(t, uint32(time.Now().Unix())))))
	waitForSamples(t, c, 2)

	c.mu.Lock()
	defer c.mu.Unlock()
	require.Contains(t, c.samples, "pickle.requests.get")
	require.Contains(t, c.samples, "pickle.scaled.kb")
	require.NotContains(t, c.samples, "pickle.tagged;dc=eu")
	require.NotContains(t, c.samples, "pickle.ignored.x")
}

func TestPickleBadFramesAreSkipped(t *testing.T) {
	c := newPickleCollector(t, false)
	good := frame(pickledAt(t, uint32(time.Now().Unix())))

	var stream bytes.Buffer
	stream.Write(frame([]byte("cos\nsystem\n(S'id'\ntR.")))
	stream.Write(frame([]byte{0x80, 0x02, 0x4e, 0x2e}))
	stream.Write(good)
	c.ProcessPickleReader(&stream)
	waitForSamples(t, c, 3)

	require.Equal(t, float64(2), testutil.ToFloat64(c.pickleFailures))
	require.Equal(t, float64(0), testutil.ToFloat64(c.pickleFrameErrors))
}

func TestPickleOversizedFrameEndsStream(t *testing.T) {
	c := newPickleCollector(t, false)
	good := frame(pickledAt(t, uint32(time.Now().Unix())))

	var stream bytes.Buffer
	stream.Write([]byte{0xff, 0xff, 0xff, 0xff})
	stream.Write(good)
	c.ProcessPickleReader(&stream)

	require.Equal(t, float64(1), testutil.ToFloat64(c.pickleFrameErrors))
	require.Equal(t, float64(0), testutil.ToFloat64(c.pickleFailures))
	require.Equal(t, good, stream.Bytes(), "the frame after an oversized header must not be read")
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Empty(t, c.samples)
}

func TestPickleTruncatedStream(t *testing.T) {
	c := newPickleCollector(t, false)
	good := frame(pickledAt(t, uint32(time.Now().Unix())))
	c.ProcessPickleReader(bytes.NewReader(good[:len(good)-5]))
	require.Equal(t, float64(0), testutil.ToFloat64(c.pickleFailures))
	require.Equal(t, float64(0), testutil.ToFloat64(c.pickleFrameErrors), "a connection that drops mid frame is not a protocol error")
}

func TestProcessPoint(t *testing.T) {
	c := newPickleCollector(t, false)
	ts := time.Now().Unix()

	c.processPoint(reader.PickledPoint{Path: "pickle.requests.post", Timestamp: float64(ts) + 0.5, Value: 4})
	c.sampleCh <- nil

	s := c.samples["pickle.requests.post"]
	require.NotNil(t, s)
	require.Equal(t, "pickle_requests_total", s.Name)
	require.Equal(t, prometheus.Labels{"method": "post"}, s.Labels)
	require.Equal(t, float64(4), s.Value)
	require.Equal(t, ts, s.Timestamp.Unix())
	require.Equal(t, 500*time.Millisecond, time.Duration(s.Timestamp.Nanosecond()))
}

// A Dropwizard style protocol 0 pickle, with the value as a quoted string,
// goes through the same mapping as any other.
func TestPickleProtocol0Dropwizard(t *testing.T) {
	c := newPickleCollector(t, false)
	now := time.Now().Unix()
	payload := []byte("(l(S'pickle.requests.put'\n(L" + strconv.FormatInt(now, 10) + "L\nS'11'\ntta.")
	c.ProcessPickleReader(bytes.NewReader(frame(payload)))
	waitForSamples(t, c, 1)

	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.samples["pickle.requests.put"]
	require.NotNil(t, s)
	require.Equal(t, "pickle_requests_total", s.Name)
	require.Equal(t, prometheus.Labels{"method": "put"}, s.Labels)
	require.Equal(t, float64(11), s.Value)
}

func TestProcessLinesStopsWhenChannelsClose(t *testing.T) {
	c := &GraphiteCollector{
		lineCh:   make(chan string),
		pickleCh: make(chan []reader.PickledPoint),
	}
	done := make(chan struct{})
	go func() {
		c.processLines()
		close(done)
	}()
	close(c.lineCh)
	close(c.pickleCh)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("processLines did not return after both channels closed")
	}
}
