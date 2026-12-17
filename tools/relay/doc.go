// Package relay is a client for the Cyber Relay data plane (/v1/*): asset
// search, web search and fetch, hash lookup, captcha solving, SMS numbers and
// the proxy pool. Sub-key management (/v1/keys*) is deliberately absent.
//
// The relay generates its reference, docs/openapi.json, from the route table
// that also serves the API. api.gen.go is generated from that file: the types,
// one Client method per operation and the operation table of the relay
// command, so the client covers exactly what the relay documents. The spec is
// not kept in this repository (cyber-relay is private). Take it from a local
// cyber-relay checkout at the -ref below, into testdata/, which git ignores,
// then regenerate:
//
//	mkdir -p tools/relay/testdata
//	git -C <cyber-relay> show <ref>:docs/openapi.json > tools/relay/testdata/openapi.json
//	go generate ./tools/relay
//
// With the spec present, `go test ./tools/relay` fails when api.gen.go does
// not match it. To follow a newer relay, change -ref below, copy the spec at
// that ref and regenerate.
package relay

//go:generate go run ./internal/gen/cmd -ref bfe4646914b4b7ce927e34818eb903629ec26d3b
