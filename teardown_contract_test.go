// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pulsar

import (
	"context"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conduitio-labs/conduit-connector-pulsar/test"
	"github.com/conduitio/conduit-commons/config"
	sdk "github.com/conduitio/conduit-connector-sdk"
	"github.com/matryer/is"
)

// blackHole is a TCP listener that accepts connections and never answers, so a
// Pulsar client blocks waiting for the broker.
type blackHole struct {
	ln       net.Listener
	accepted chan struct{}

	mu    sync.Mutex
	conns []net.Conn
	once  sync.Once
}

func newBlackHole(t *testing.T) *blackHole {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &blackHole{ln: ln, accepted: make(chan struct{})}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b.mu.Lock()
			b.conns = append(b.conns, c)
			b.mu.Unlock()
			b.once.Do(func() { close(b.accepted) })
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, c := range b.conns {
			_ = c.Close()
		}
	})

	return b
}

// goroutineBlockedIn reports whether a goroutine has every given substring in
// its stack.
func goroutineBlockedIn(substrs ...string) bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range strings.Split(string(buf), "\n\n") {
		all := true
		for _, s := range substrs {
			if !strings.Contains(g, s) {
				all = false

				break
			}
		}
		if all {
			return true
		}
	}

	return false
}

func waitBlockedIn(t *testing.T, substrs ...string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !goroutineBlockedIn(substrs...) {
		if time.Now().After(deadline) {
			t.Fatalf("no goroutine is blocked in %v", substrs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func teardownWithin(t *testing.T, src sdk.Source, d time.Duration) {
	t.Helper()
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- src.Teardown(context.Background()) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("Teardown did not return within %v", d)
	}
	t.Logf("Teardown returned after %v", time.Since(start))
}

func contractCfg(t *testing.T, url, topic, batch string) config.Config {
	t.Helper()

	return config.Config{
		"url":              url,
		"topic":            topic,
		"subscriptionName": topic + "-subscription",
		"disableLogging":   "true",
		"sdk.batch.size":   batch,
	}
}

// TestSource_TeardownContract_OpenBlocked blocks Open in Subscribe (the broker
// accepts the connection and never answers), behind the real SDK middleware,
// and checks that Teardown returns promptly (SDK v0.18 cancels the Open ctx at
// Teardown and skips the connector's Teardown after 30 s) and that Open after
// Teardown fails. The client's operation timeout is 30 s, so without the ctx
// watcher in Open the test fails.
func TestSource_TeardownContract_OpenBlocked(t *testing.T) {
	for _, batch := range []string{"0", "10"} {
		t.Run("batch="+batch, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()

			bh := newBlackHole(t)
			src := NewSource()
			cfg := contractCfg(t, "pulsar://"+bh.ln.Addr().String(), "contract-open-blocked", batch)
			is.NoErr(sdk.Util.ParseConfig(ctx, cfg, src.Config(), Connector.NewSpecification().SourceParams))

			openDone := make(chan error, 1)
			go func() { openDone <- src.Open(ctx, nil) }()

			select {
			case <-bh.accepted:
			case err := <-openDone:
				t.Fatalf("Open returned before reaching the broker: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("Open never connected to the broker")
			}
			// The goroutine must really be blocked in the target site, or the
			// test passes vacuously.
			waitBlockedIn(t, "pulsar.(*Source).Open", "pulsar.subscribe(")
			waitBlockedIn(t, "pulsar.(*client).Subscribe")

			teardownWithin(t, src, 5*time.Second)

			select {
			case err := <-openDone:
				is.True(err != nil) // a blocked Open must fail, not succeed
			case <-time.After(5 * time.Second):
				t.Fatal("Open did not return after Teardown")
			}

			is.True(src.Open(ctx, nil) != nil) // Open after Teardown errors
		})
	}
}

// TestSource_TeardownContract_ReadBlocked blocks in Read on an empty topic.
func TestSource_TeardownContract_ReadBlocked(t *testing.T) {
	for _, batch := range []string{"0", "10"} {
		t.Run("batch="+batch, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()

			topic := test.SetupTopicName(t, is)
			src := NewSource()
			is.NoErr(sdk.Util.ParseConfig(ctx, contractCfg(t, test.PulsarURL, topic, batch), src.Config(), Connector.NewSpecification().SourceParams))
			is.NoErr(src.Open(ctx, nil))

			readDone := make(chan error, 1)
			go func() {
				// Plain Read in passthrough; the read-ahead goroutine also
				// blocks in Source.Read when batching is on.
				_, err := src.Read(ctx)
				readDone <- err
			}()
			waitBlockedIn(t, "pulsar.(*Source).Read", "(*consumer).Receive")

			teardownWithin(t, src, 5*time.Second)
			select {
			case err := <-readDone:
				is.True(err != nil)
			case <-time.After(5 * time.Second):
				t.Fatal("Read did not return after Teardown")
			}
			is.True(src.Open(ctx, nil) != nil)
		})
	}
}

// TestSource_ReadHonoursCtx cancels the Read ctx without a Teardown: Receive
// must return, which is what the SDK relies on in passthrough mode.
func TestSource_ReadHonoursCtx(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	topic := test.SetupTopicName(t, is)
	src := &Source{}
	is.NoErr(sdk.Util.ParseConfig(ctx, contractCfg(t, test.PulsarURL, topic, "0"), src.Config(), Connector.NewSpecification().SourceParams))
	is.NoErr(src.Open(ctx, nil))
	defer func() { is.NoErr(src.Teardown(ctx)) }()

	readCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := src.Read(readCtx); done <- err }()
	waitBlockedIn(t, "pulsar.(*Source).Read", "(*consumer).Receive")
	cancel()
	select {
	case err := <-done:
		is.True(err != nil)
	case <-time.After(5 * time.Second):
		t.Fatal("Read did not return after its ctx was cancelled")
	}
}

func TestSource_TeardownContract_NoOpen(t *testing.T) {
	is := is.New(t)
	src := NewSource()
	is.NoErr(src.Teardown(context.Background()))
	is.True(src.Open(context.Background(), nil) != nil)
}

// TestSource_Teardown_RedeliversUnacked checks invariant 1: messages read but
// not acked are not acked to Pulsar by Teardown, so the next Open gets them
// again.
func TestSource_Teardown_RedeliversUnacked(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	topic := test.SetupTopicName(t, is)
	cfgMap := newSourceCfg(topic)
	recs := generatePulsarMsgs(1, 3)
	producePulsarMsgs(is, topic, recs)

	for range 2 { // second run must see the same three messages
		src := NewSource()
		is.NoErr(sdk.Util.ParseConfig(ctx, cfgMap, src.Config(), Connector.NewSpecification().SourceParams))
		is.NoErr(src.Open(ctx, nil))
		for _, want := range recs {
			rec, err := src.Read(ctx)
			is.NoErr(err)
			is.Equal(want.Key, string(rec.Key.Bytes()))
		}
		is.NoErr(src.Teardown(ctx)) // no Ack was sent
	}
}

// TestSource_Open_NewSubscription opens without a subscription name and
// without a position: the connector assigns one. Pulsar rejects an empty
// subscription name, so Open must resolve it before subscribing.
func TestSource_Open_NewSubscription(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	topic := test.SetupTopicName(t, is)
	cfgMap := newSourceCfg(topic)
	delete(cfgMap, "subscriptionName")
	recs := generatePulsarMsgs(1, 1)
	producePulsarMsgs(is, topic, recs)

	src := NewSource()
	is.NoErr(sdk.Util.ParseConfig(ctx, cfgMap, src.Config(), Connector.NewSpecification().SourceParams))
	is.NoErr(src.Open(ctx, nil))
	defer func() { is.NoErr(src.Teardown(ctx)) }()

	rec, err := src.Read(ctx)
	is.NoErr(err)
	is.Equal(recs[0].Key, string(rec.Key.Bytes()))
}

// TestSource_Open_SubscriptionMismatch fails before any client is created.
func TestSource_Open_SubscriptionMismatch(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	// Unreachable URL: a client would block or fail differently; the mismatch
	// must be reported first.
	src := NewSource()
	cfgMap := map[string]string{"url": "pulsar://127.0.0.1:1", "topic": "t", "subscriptionName": "a"}
	is.NoErr(sdk.Util.ParseConfig(ctx, cfgMap, src.Config(), Connector.NewSpecification().SourceParams))
	pos := Position{SubscriptionName: "b"}.ToSDKPosition()
	err := src.Open(ctx, pos)
	is.True(err != nil)
	is.True(strings.Contains(err.Error(), "different subscription name"))
	is.NoErr(src.Teardown(ctx))
}

// TestSource_BatchDefaultsStayPassthrough pins the effective defaults: SDK
// v0.18 defaults sdk.batch.size to 100, which would silently turn on batching.
func TestSource_BatchDefaultsStayPassthrough(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	src := NewSource()

	// Before any parsing: the pin in NewSource is what makes the generated
	// spec (connector.yaml, README) say 0.
	pinned, ok := src.Config().(*SourceConfig)
	is.True(ok)
	is.True(pinned.BatchSize != nil && *pinned.BatchSize == 0)
	is.True(pinned.BatchDelay != nil && *pinned.BatchDelay == 0)

	err := sdk.Util.ParseConfig(
		ctx,
		config.Config{"url": "pulsar://localhost:6650", "topic": "t"},
		src.Config(),
		Connector.NewSpecification().SourceParams,
	)
	is.NoErr(err)

	cfg, ok := src.Config().(*SourceConfig)
	is.True(ok)
	is.True(cfg.BatchSize != nil)
	is.True(cfg.BatchDelay != nil)
	is.Equal(*cfg.BatchSize, 0)
	is.Equal(*cfg.BatchDelay, time.Duration(0))

	params := Connector.NewSpecification().SourceParams
	is.Equal(params["sdk.batch.size"].Default, "0")
}
