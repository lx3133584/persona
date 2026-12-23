// Package integration holds the todolist tests that import the assistant package. They live here, not in todolist, so
// building todolist's own tests does not compile the assistant package a second time: the assistant depends on todolist,
// and Go recompiles everything that depends on a package whose in-package tests change it.
//
//persona:layer testkit
package integration
