// Package integration holds the tests that drive taking a card back end to end through the assistant package's exported
// API: an Agent's tool call raises the card, card_withdraw takes it back, and the history, the apps and whoever waits on
// the card see how it ended. They live here, not in the assistant root, so the root's test binary does not grow.
//
//persona:layer testkit
package integration
