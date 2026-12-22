// Package integration holds the tests of the reply-draft cards that need the whole assistant: a draft handed in by an
// Inbox item's conversation, turned down on its card and written again, on PostgreSQL and through the assistant's HTTP
// handler and tools. They live here, not in the assistant package, which only shrinks (docs/server/architecture.md "The
// assistant root package").
//
//persona:layer testkit
package integration
