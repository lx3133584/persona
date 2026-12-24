// Package integration holds the tests that drive scheduled tasks end to end through the assistant package's exported
// API: an Agent's tool call or the owner's app sets where a task runs and what it may do, and what the computer is
// asked to start says what it really runs with. They live here, not in the assistant root, so the root's test binary
// does not grow.
//
//persona:layer testkit
package integration
