// Package taskfile holds the tests of what Taskfile.yml's tasks and the workflows' steps run,
// which are shell, not Go, and of when a workflow runs: each runs the real task, or a workflow
// step's script, in a world of stand-ins that record what they are asked (world_test.go). A
// package of its own, so they run beside cmd/image's tests rather than within them.
package taskfile
