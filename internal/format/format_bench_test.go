package format

import (
	"runtime"
	"testing"
)

func BenchmarkFormatProto(b *testing.B) {
	src := []byte(`// Copyright header comment.
edition = "2024";

package   acme.payments.v1 ;

import "google/protobuf/timestamp.proto";
import "google/protobuf/duration.proto";

// PaymentStatus enumerates lifecycle states.
export enum PaymentStatus {
  PAYMENT_STATUS_UNSPECIFIED = 0; // default
  PAYMENT_STATUS_AUTHORIZED  = 1;
  PAYMENT_STATUS_CAPTURED    = 2;
}

// ChargeRequest initiates a payment charge.
export message ChargeRequest {
  string   idempotency_key = 1;
  int64    amount_minor    = 2;
  string   currency        = 3;
  PaymentStatus status     = 4;
  google.protobuf.Timestamp created_at = 5;
  google.protobuf.Duration  timeout    = 6;
}

export message ChargeResponse {
  string charge_id = 1;
}

service PaymentService {
  rpc Charge ( ChargeRequest ) returns ( ChargeResponse ) ;
}
`)

	b.ReportAllocs()
	for b.Loop() {
		out, err := FormatFile("acme/payments/v1/payment.proto", src)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(out)
	}
}

func BenchmarkFormatYAMLManifestWithComments(b *testing.B) {
	src := []byte(`# Module configuration for acme payments.
module: example.com/acme/payments
root: proto

# External dependencies.
deps:
  example.com/ext/money: v1.2.0
  example.com/ext/audit: v0.4.0

replace:
  example.com/ext/audit: ../audit

trust:
  posture: allow-unsigned
  allow_local: true

lint:
  rulesets:
    - alias: std
      path: ./rules
  disallow_comment_ignores: false

breaking:
  against: main
  rulesets:
    - alias: std
      path: ./rules

generate:
  overrides:
    - files:
        - "**/*.proto"
      option: go_package
      value: github.com/acme/payments/gen
  plugins:
    - ref: ghcr.io/acme/protoc-gen-go:v1.36.0
      out: gen/go
      opt: paths=source_relative
`)

	b.ReportAllocs()
	for b.Loop() {
		out, err := FormatFile("pb.yaml", src)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(out)
	}
}

func BenchmarkFormatYAMLRuleFileNoComments(b *testing.B) {
	src := []byte(`celEnv: 1
functions:
  - name: isPascal
    params:
      - name: s
        type: string
    returns: bool
    cel: s.matches("^[A-Z][A-Za-z0-9]*$")
rules:
  - id: MESSAGE_PASCAL_CASE
    kind: lint
    target: message
    severity: error
    cel: isPascal(message.name)
    message: message name must be PascalCase
  - id: NO_MESSAGE_DELETE
    kind: breaking
    target: message
    severity: error
    cel: new != null
    message: message must not be deleted
`)

	b.ReportAllocs()
	for b.Loop() {
		out, err := FormatFile("style.rules.yaml", src)
		if err != nil {
			b.Fatal(err)
		}
		runtime.KeepAlive(out)
	}
}
