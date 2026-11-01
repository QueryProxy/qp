// Package api holds the QueryProxy REST API client generated from the
// server's OpenAPI document (ADR-030).
//
// api/openapi.yaml is a verbatim copy of docs/openapi.yaml in the QueryProxy
// server repository. To follow a new server release, replace that file and run
// `go generate ./...`; client.gen.go is never edited by hand.
package api

//go:generate go tool oapi-codegen -config ../../api/oapi-codegen.yaml ../../api/openapi.yaml
