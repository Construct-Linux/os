package main

import (
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A release's version is its date and the day's build number, YYYYMMDD.N, tagged vYYYYMMDD.N:
// systemd-sysupdate compares versions segment by segment, numerically, so the 10th build of a day
// is newer than its 9th, and every day's newer than the last's. File names carry the version
// without the v (internal/update Names).

// calver is a release's version's form: its day and its number, from 1.
var calver = regexp.MustCompile(`^([0-9]{8})\.([1-9][0-9]*)$`)

// parseCalVer is a release's version read, its day - one the calendar has - and its number: the
// one reading of it, for usb -version, the time a release stands for, the next version from the
// tags, and what an index lists.
func parseCalVer(version string) (day time.Time, n int, err error) {
	m := calver.FindStringSubmatch(version)
	if m == nil {
		return time.Time{}, 0, fmt.Errorf("version %q is not a release's, YYYYMMDD.N", version)
	}
	if day, err = time.Parse("20060102", m[1]); err != nil {
		return time.Time{}, 0, fmt.Errorf("version %q: %w", version, err)
	}
	if n, err = strconv.Atoi(m[2]); err != nil {
		return time.Time{}, 0, fmt.Errorf("version %q: %w", version, err)
	}
	return day, n, nil
}

// builtAt is the time a version stands for, which every file of its root is stamped with: a
// release's day and its build number as seconds into it (20261005.2 is 00:00:02 that day), a
// development build's its own time (20261005.142233). The same version is the same time - the same
// tree is the same image - and each release's differs, as the caches that key on it need. A
// version it refuses is one no build makes.
func builtAt(version string) (time.Time, error) {
	// A build's time first: its six digits are a release's form too (YYYYMMDD.N), and as a number
	// of seconds they would be a day and a half.
	if t, err := time.Parse("20060102.150405", version); err == nil {
		return t, nil
	}
	day, n, err := parseCalVer(version)
	if err != nil {
		return time.Time{}, fmt.Errorf("version %q is neither a release's (YYYYMMDD.N) nor a build's time", version)
	}
	return day.Add(time.Duration(n) * time.Second), nil
}

// nextVersion is the version after the tags already published on day: the day's first build is
// .1, and a day's next one more than its highest, whatever was skipped between.
func nextVersion(day time.Time, tags []string) string {
	date := day.UTC().Format("20060102")
	n := 0
	for _, t := range tags {
		d, k, err := parseCalVer(strings.TrimPrefix(strings.TrimPrefix(t, "refs/tags/"), "v"))
		if err == nil && d.Format("20060102") == date && k > n { //nomutant:conditionals-boundary k equal to n sets n to the value it holds
			n = k
		}
	}
	return fmt.Sprintf("%s.%d", date, n+1)
}

// releaseVersion prints the next version, from the tags the remote has: the builder asks it once,
// before it builds, and tags what it built with it.
func releaseVersion(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("release-version takes no arguments")
	}
	// The builder's checkout is a clone of the repository whose tags are the releases'.
	const remote = "origin"
	day := time.Now().UTC()
	out, err := output(exec.Command("git", "ls-remote", "--tags", remote, "refs/tags/v"+day.Format("20060102")+".*"))
	if err != nil {
		return err
	}
	var tags []string
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			tags = append(tags, f[1])
		}
	}
	fmt.Println(nextVersion(day, tags))
	return nil
}
