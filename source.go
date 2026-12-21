// Copyright © 2024 Meroxa, Inc.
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
	"encoding/json"
	"fmt"
	"time"

	"github.com/apache/pulsar-client-go/pulsar"
	"github.com/apache/pulsar-client-go/pulsar/log"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-connector-sdk"
	"github.com/google/uuid"
)

type Source struct {
	sdk.UnimplementedSource

	client   pulsar.Client
	consumer pulsar.Consumer
	config   SourceConfig
}

func (s *Source) Config() sdk.SourceConfig {
	return &s.config
}

// NewSource returns the source wrapped in the SDK middleware.
//
// The source stays in passthrough mode (sdk.batch.size and sdk.batch.delay
// default to 0), as in earlier releases. SDK v0.18 would otherwise default the
// batch size to 100 and silently turn on read-ahead batching. Pinning the
// defaults here also keeps connector.yaml and the README saying "0". Moving to
// batching is a separate decision.
func NewSource() sdk.Source {
	s := &Source{}
	batchSize, batchDelay := 0, time.Duration(0)
	s.config.BatchSize = &batchSize
	s.config.BatchDelay = &batchDelay

	return sdk.SourceWithMiddleware(s)
}

func (s *Source) Open(ctx context.Context, pos opencdc.Position) error {
	if err := s.resolveSubscription(ctx, pos); err != nil {
		return err
	}

	var logger log.Logger
	if s.config.DisableLogging {
		logger = log.DefaultNopLogger()
	}

	client, err := pulsar.NewClient(pulsar.ClientOptions{
		URL:                        s.config.URL,
		ConnectionTimeout:          s.config.ConnectionTimeout,
		OperationTimeout:           s.config.OperationTimeout,
		MaxConnectionsPerBroker:    s.config.MaxConnectionsPerBroker,
		MemoryLimitBytes:           s.config.MemoryLimitBytes,
		EnableTransaction:          s.config.EnableTransaction,
		TLSKeyFilePath:             s.config.TLSKeyFilePath,
		TLSCertificateFile:         s.config.TLSCertificateFile,
		TLSTrustCertsFilePath:      s.config.TLSTrustCertsFilePath,
		TLSAllowInsecureConnection: s.config.TLSAllowInsecureConnection,
		TLSValidateHostname:        s.config.TLSValidateHostname,

		Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("failed to create client: %w", err)
	}
	sdk.Logger(ctx).Debug().Msg("Created Pulsar client")

	consumer, err := subscribe(ctx, client, pulsar.ConsumerOptions{
		Topic:                       s.config.Topic,
		SubscriptionName:            s.config.SubscriptionName,
		Type:                        pulsar.Exclusive,
		SubscriptionInitialPosition: pulsar.SubscriptionPositionEarliest,
	})
	if err != nil {
		// The SDK does not promise Teardown after a failed Open.
		client.Close()

		return fmt.Errorf("failed to create consumer: %w", err)
	}
	sdk.Logger(ctx).Debug().Msg("created pulsar consumer")

	s.client = client
	s.consumer = consumer

	return nil
}

// resolveSubscription sets the subscription name from the position or, on the
// first run, assigns a new one.
//
// Open runs it before touching the broker, so a bad position or a name
// mismatch fails without leaving a client behind. The consumer needs the name:
// Pulsar rejects an empty one.
func (s *Source) resolveSubscription(ctx context.Context, pos opencdc.Position) error {
	if pos != nil {
		p, err := parsePosition(pos)
		if err != nil {
			return err
		}

		if s.config.SubscriptionName != "" && s.config.SubscriptionName != p.SubscriptionName {
			return fmt.Errorf("the old position contains a different subscription name than the connector configuration (%q vs %q), please check if the configured subscription name changed since the last run", p.SubscriptionName, s.config.SubscriptionName)
		}

		s.config.SubscriptionName = p.SubscriptionName

		sdk.Logger(ctx).Info().Str("subscriptionName", s.config.SubscriptionName).Msg("resuming from position")
	}

	if s.config.SubscriptionName == "" {
		// this must be the first run of the connector, create a new group ID
		s.config.SubscriptionName = uuid.NewString()
		sdk.Logger(ctx).Info().Str("subscriptionName", s.config.SubscriptionName).Msg("assigning source to new subscription")
	}

	return nil
}

// subscribe creates the consumer, returning as soon as ctx is done.
//
// client.Subscribe has no ctx parameter. It retries the lookup and subscribe
// requests until the client's operation timeout (30 s unless operationTimeout
// is set) and closing the client does not stop that loop, because the
// connection pool keeps opening connections after Close. SDK v0.18 cancels the
// Open ctx at Teardown and skips our Teardown if Open has not returned within
// 30 s, so Open must not wait for Subscribe. The abandoned call finishes in
// the background within the operation timeout; whatever it created is closed
// there, unacked (invariant 1), and the client is closed with it.
func subscribe(ctx context.Context, client pulsar.Client, opts pulsar.ConsumerOptions) (pulsar.Consumer, error) {
	type result struct {
		consumer pulsar.Consumer
		err      error
	}
	done := make(chan result, 1)
	go func() {
		c, err := client.Subscribe(opts)
		done <- result{c, err}
	}()

	select {
	case r := <-done:
		return r.consumer, r.err
	case <-ctx.Done():
		go func() {
			if r := <-done; r.consumer != nil {
				r.consumer.Close()
			}
			client.Close()
		}()

		return nil, fmt.Errorf("subscribe aborted: %w", ctx.Err())
	}
}

func (s *Source) Read(ctx context.Context) (opencdc.Record, error) {
	// Invariant 1: Read never acks. Receive only hands the message to Conduit;
	// it is acked to Pulsar in Ack, after Conduit acked the record. Receive
	// returns when ctx is cancelled.
	msg, err := s.consumer.Receive(ctx)
	if err != nil {
		return opencdc.Record{}, fmt.Errorf("failed to receive message: %w", err)
	}

	position := Position{
		MessageID:        msg.ID().Serialize(),
		SubscriptionName: s.config.SubscriptionName,
	}
	sdkPos := position.ToSDKPosition()

	metadata := opencdc.Metadata{"pulsar.topic": msg.Topic()}
	metadata.SetCreatedAt(msg.EventTime())

	key := opencdc.RawData(msg.Key())
	payload := opencdc.RawData(msg.Payload())

	newRecord := sdk.Util.Source.NewRecordCreate(sdkPos, metadata, key, payload)

	sdk.Logger(ctx).Trace().Msg("received message")

	return newRecord, nil
}

func (s *Source) Ack(ctx context.Context, position opencdc.Position) error {
	parsed, err := parsePosition(position)
	if err != nil {
		return err
	}

	msgID, err := pulsar.DeserializeMessageID(parsed.MessageID)
	if err != nil {
		return fmt.Errorf("failed to deserialize message ID: %w", err)
	}

	sdk.Logger(ctx).Trace().Str("MessageID", msgID.String()).Msg("acked message")

	// Invariant 1: a message is acked to Pulsar only here, after Conduit acked
	// the record.
	err = s.consumer.AckID(msgID)
	if err != nil {
		return fmt.Errorf("failed to ack message: %w", err)
	}
	return nil
}

func (s *Source) Teardown(ctx context.Context) error {
	// Invariant 1/3: Teardown never acks. Closing the consumer leaves every
	// unacked message on the (exclusive) subscription, so Pulsar redelivers it
	// on the next Open.
	if s.consumer != nil {
		s.consumer.Close()
	}

	if s.client != nil {
		s.client.Close()
	}

	sdk.Logger(ctx).Debug().Msg("source teardown complete")

	return nil
}

type Position struct {
	MessageID        []byte `json:"messageID"`
	SubscriptionName string `json:"subscriptionName"`
}

func parsePosition(pos opencdc.Position) (Position, error) {
	var p Position
	err := json.Unmarshal(pos, &p)
	if err != nil {
		return Position{}, fmt.Errorf("failed to unmarshal position: %w", err)
	}
	return p, nil
}

func (p Position) ToSDKPosition() opencdc.Position {
	bs, err := json.Marshal(p)
	if err != nil {
		// this error should not be possible
		panic(fmt.Errorf("error marshaling position to JSON: %w", err))
	}

	return bs
}
