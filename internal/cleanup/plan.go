// Package cleanup frees disk space that Docker fills up over time: images
// built by earlier deploys, images of deleted apps and previews, untagged
// leftovers of updated images, old panel images and build cache. It never
// touches volumes, and never removes an image that a service runs or could
// roll back to.
package cleanup

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/SimpleAOB/SimplePanel/internal/docker"
)

// BuildRepoPrefix is the repository prefix of images SimplePanel builds:
// simplepanel/<service>:<deployment id>.
const BuildRepoPrefix = "simplepanel/"

// Removal is one image reference the plan deletes.
type Removal struct {
	Ref    string `json:"ref"`
	Reason string `json:"reason"` // "old-build", "deleted-app", "old-panel"
	Bytes  int64  `json:"bytes"`  // space freed, 0 if the image keeps another tag
}

// Inputs is what a plan is made from.
type Inputs struct {
	Images       []docker.ImageSummary
	InUse        map[string]bool // image IDs and refs used by any container
	ServiceRefs  []string        // images of Swarm service specs, current and previous
	AppServices  map[string]bool // Swarm service names of apps that exist
	Keep         int             // newest build images kept per app
	PanelRepo    string          // e.g. ghcr.io/simpleaob/simplepanel
	BusyServices map[string]bool // apps with a deploy running: left alone
}

// splitRef splits repo:tag, leaving a registry port alone.
func splitRef(ref string) (repo, tag string) {
	ref, _, _ = strings.Cut(ref, "@")
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i:], "/") {
		return ref, ""
	}
	return ref[:i], ref[i+1:]
}

// protectedRefs expands service image refs into the forms an image
// summary lists: repo:tag and repo@digest.
func protectedRefs(refs []string) map[string]bool {
	out := map[string]bool{}
	for _, r := range refs {
		if r == "" {
			continue
		}
		name, digest, hasDigest := strings.Cut(r, "@")
		out[name] = true
		if !strings.Contains(name[strings.LastIndex(name, "/")+1:], ":") {
			out[name+":latest"] = true
		}
		if hasDigest {
			repo, _ := splitRef(name)
			out[repo+"@"+digest] = true
		}
	}
	return out
}

func uniqueBytes(img docker.ImageSummary) int64 {
	if img.SharedSize > 0 && img.SharedSize <= img.Size {
		return img.Size - img.SharedSize
	}
	return img.Size
}

// Plan decides which image references to delete. It is a pure function so
// the rules can be tested without Docker.
func Plan(in Inputs) []Removal {
	keep := max(in.Keep, 1)
	refs := protectedRefs(in.ServiceRefs)
	protected := func(img docker.ImageSummary) bool {
		// Services can name an image by ID (sha256:...), which Swarm
		// never tries to pull; that covers rollback targets too.
		if in.InUse[img.ID] || refs[img.ID] {
			return true
		}
		for _, t := range img.RepoTags {
			if refs[t] || in.InUse[t] {
				return true
			}
		}
		for _, d := range img.RepoDigests {
			if refs[d] {
				return true
			}
		}
		return false
	}

	type tagged struct {
		img *docker.ImageSummary
		ref string
		n   int64
	}
	builds := map[string][]tagged{}
	var panel []tagged
	for i := range in.Images {
		img := &in.Images[i]
		for _, t := range img.RepoTags {
			repo, tag := splitRef(t)
			if strings.HasPrefix(repo, BuildRepoPrefix) {
				if n, err := strconv.ParseInt(tag, 10, 64); err == nil {
					builds[repo] = append(builds[repo], tagged{img, t, n})
				}
			} else if in.PanelRepo != "" && repo == in.PanelRepo {
				panel = append(panel, tagged{img, t, img.Created})
			}
		}
	}

	var out []Removal
	removing := map[string]int{} // image ID -> tags being removed
	add := func(t tagged, reason string) {
		out = append(out, Removal{Ref: t.ref, Reason: reason})
		removing[t.img.ID]++
	}

	repos := make([]string, 0, len(builds))
	for r := range builds {
		repos = append(repos, r)
	}
	slices.Sort(repos)
	for _, repo := range repos {
		svc := strings.TrimPrefix(repo, BuildRepoPrefix)
		if in.BusyServices[svc] {
			continue
		}
		list := builds[repo]
		slices.SortFunc(list, func(a, b tagged) int { return cmp.Compare(b.n, a.n) })
		exists := in.AppServices[svc]
		for i, t := range list {
			if exists && i < keep {
				continue
			}
			// The same image can carry a kept tag too (a redeploy that built
			// nothing new); untagging the old one is harmless then.
			if protected(*t.img) {
				continue
			}
			if exists {
				add(t, "old-build")
			} else {
				add(t, "deleted-app")
			}
		}
	}

	// Panel images: whatever the panel service runs or would roll back to
	// is protected; the newest is kept too, in case an update has pulled
	// it and not switched over yet.
	slices.SortFunc(panel, func(a, b tagged) int { return cmp.Compare(b.n, a.n) })
	var newest string
	if len(panel) > 0 {
		newest = panel[0].img.ID
	}
	for _, t := range panel {
		if t.img.ID == newest || protected(*t.img) {
			continue
		}
		add(t, "old-panel")
	}

	// Space is freed only when every tag of an image goes.
	byID := map[string]docker.ImageSummary{}
	for _, img := range in.Images {
		byID[img.ID] = img
	}
	refImage := map[string]string{}
	for _, img := range in.Images {
		for _, t := range img.RepoTags {
			refImage[t] = img.ID
		}
	}
	counted := map[string]bool{}
	for i := range out {
		id := refImage[out[i].Ref]
		if img := byID[id]; !counted[id] && removing[id] >= len(img.RepoTags) {
			out[i].Bytes = uniqueBytes(img)
			counted[id] = true
		}
	}
	return out
}

// DanglingBytes estimates what pruning untagged images frees: those no
// container uses.
func DanglingBytes(images []docker.ImageSummary, inUse map[string]bool) int64 {
	var n int64
	for _, img := range images {
		tagged := false
		for _, t := range img.RepoTags {
			if t != "<none>:<none>" {
				tagged = true
			}
		}
		if !tagged && !inUse[img.ID] {
			n += uniqueBytes(img)
		}
	}
	return n
}
