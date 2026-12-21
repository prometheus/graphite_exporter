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

package e2e

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Generated with CPython 3:
//
//	N = 0x11111111
//	pickle.dumps([("rspamd.actions.add_header", (N, 2)), ("rspamd.connections", (N, 1.5))], protocol=2).hex()
//
// The timestamp N is a placeholder that the test patches to the current time.
const pickledRspamd = "80025d7100285819000000727370616d642e616374696f6e732e6164645f68656164657271014a111111114b028671028671035812000000727370616d642e636f6e6e656374696f6e7371044a11111111473ff8000000000000867105867106652e"

func TestPickleListener(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	webAddr, graphiteAddr, pickleAddr := "127.0.0.1:9108", "127.0.0.1:9109", "127.0.0.1:9110"
	exporter := exec.Command(
		filepath.Join(cwd, "..", "graphite_exporter"),
		"--web.listen-address", webAddr,
		"--graphite.listen-address", graphiteAddr,
		"--graphite.pickle-listen-address", pickleAddr,
		"--graphite.mapping-config", filepath.Join(cwd, "fixtures", "mapping.yml"),
	)
	if err := exporter.Start(); err != nil {
		t.Fatalf("execution error: %v", err)
	}
	defer exporter.Process.Kill()

	for i := range 20 {
		if i > 0 {
			time.Sleep(1 * time.Second)
		}
		resp, err := http.Get("http://" + webAddr)
		if err != nil {
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			break
		}
	}

	raw, err := hex.DecodeString(pickledRspamd)
	if err != nil {
		t.Fatal(err)
	}
	var now [4]byte
	binary.LittleEndian.PutUint32(now[:], uint32(time.Now().Unix()))
	payload := bytes.ReplaceAll(raw, []byte{0x11, 0x11, 0x11, 0x11}, now[:])
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(payload)))
	frame = append(frame, payload...)

	conn, err := net.Dial("tcp", pickleAddr)
	if err != nil {
		t.Fatalf("connection error: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write(frame); err != nil {
		t.Fatalf("write error: %v", err)
	}

	time.Sleep(5 * time.Second)

	resp, err := http.Get("http://" + path.Join(webAddr, "metrics"))
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read error: %v", err)
	}
	for _, s := range []string{"rspamd_actions{action=\"add_header\"} 2", "rspamd_connections 1.5"} {
		if !strings.Contains(string(b), s) {
			t.Fatalf("Expected %q in %q", s, b)
		}
	}
}
