// Package integration holds the tests of the reply-draft cards that need the whole assistant: what a stored card says
// and offers, and what the owner decides on it, on PostgreSQL and through the assistant's HTTP handler. They live here, not in the assistant package, which only shrinks (docs/server/architecture.md "The
// assistant root package").
//
//persona:layer testkit
package integration
