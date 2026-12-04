package portal

import (
	"cmp"
	"io/fs"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Release is one entry of the user-facing changelog.
type Release struct {
	Version string `json:"version"`
	Body    string `json:"body"`
}

var (
	changelogOnce sync.Once
	changelogList []Release
)

func releases() []Release {
	changelogOnce.Do(func() {
		entries, err := fs.ReadDir(changelogFS, "changelog")
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			body, err := fs.ReadFile(changelogFS, "changelog/"+e.Name())
			if err != nil {
				continue
			}
			changelogList = append(changelogList, Release{
				Version: strings.TrimSuffix(e.Name(), ".md"),
				Body:    string(body),
			})
		}
		sort.Slice(changelogList, func(i, j int) bool {
			return compareVersions(changelogList[i].Version, changelogList[j].Version) > 0
		})
	})
	return changelogList
}

func compareVersions(a, b string) int {
	as, bs := versionParts(a), versionParts(b)
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y int
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		if d := cmp.Compare(x, y); d != 0 {
			return d
		}
	}
	return 0
}

func versionParts(v string) []int {
	fields := strings.Split(strings.TrimPrefix(v, "v"), ".")
	out := make([]int, 0, len(fields))
	for _, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil {
			return out
		}
		out = append(out, n)
	}
	return out
}

// CurrentVersion is the newest release the deployed portal knows about.
func CurrentVersion() string {
	if rs := releases(); len(rs) > 0 {
		return rs[0].Version
	}
	return ""
}

func (s *Server) handleReleases(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, map[string]any{"current": CurrentVersion(), "releases": releases()})
}
