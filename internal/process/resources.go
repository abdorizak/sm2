package process

import (
	"os/exec"
	"strconv"
	"strings"
)

// usage is the CPU percentage and resident memory (bytes) of a process group.
type usage struct {
	cpu float64
	rss int64
}

// sampleGroups returns the resource use of every process group on the machine
// from a single ps call. It works on macOS and Linux. On any error it returns
// nil — monitoring is best-effort and must never block management.
//
// Use is summed per group because an app is its whole group: for `npm start`
// or a shell one-liner the tracked pid is only a wrapper, and the program doing
// the work is its child.
//
// Note: ps reports CPU as a lifetime average rather than an instantaneous
// sample.
func sampleGroups() map[int]usage {
	out, err := exec.Command("ps", "-A", "-o", "pgid=,%cpu=,rss=").Output()
	if err != nil {
		return nil
	}
	return parseGroups(string(out))
}

func parseGroups(out string) map[int]usage {
	groups := make(map[int]usage)
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pgid, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		cpu, _ := strconv.ParseFloat(f[1], 64)
		rssKB, _ := strconv.ParseInt(f[2], 10, 64)
		u := groups[pgid]
		u.cpu += cpu
		u.rss += rssKB * 1024
		groups[pgid] = u
	}
	return groups
}

// sampleResources returns the CPU percentage and resident memory (bytes) of
// the process group led by pid — an app and everything it started.
func sampleResources(pid int) (cpuPercent float64, rssBytes int64) {
	u := sampleGroups()[pid]
	return u.cpu, u.rss
}
