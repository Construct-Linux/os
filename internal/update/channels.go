package update

// Channels are what a release is offered on, each its own sysupdate component
// (sysupdate.<channel>.d), which cmd/image writes and construct channel follows. DefaultChannel,
// the first, is also the default component, which a machine that names none follows: testing,
// which every release goes to (release:publish, Taskfile's FIRST_CHANNEL); stable has only what a
// person promoted, and a machine following a channel no release reaches never updates.
const DefaultChannel = "testing"

var Channels = []string{DefaultChannel, "stable"}
