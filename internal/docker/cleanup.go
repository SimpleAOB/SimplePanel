package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

// ImageSummary is one entry of GET /images/json.
type ImageSummary struct {
	ID          string   `json:"Id"`
	RepoTags    []string `json:"RepoTags"`
	RepoDigests []string `json:"RepoDigests"`
	Created     int64    `json:"Created"`
	Size        int64    `json:"Size"`
	SharedSize  int64    `json:"SharedSize"`
}

// Images lists the top-level images in the local store.
func (c *Client) Images(ctx context.Context) ([]ImageSummary, error) {
	var out []ImageSummary
	err := c.doJSON(ctx, http.MethodGet, "/images/json", nil, nil, &out)
	return out, err
}

// ImageRemove deletes one image reference (a tag, or an ID). Without
// force Docker refuses images that a container, running or stopped, still
// uses; that refusal is how cleanup never breaks a service.
func (c *Client) ImageRemove(ctx context.Context, ref string) error {
	return c.doJSON(ctx, http.MethodDelete, "/images/"+url.PathEscape(ref), nil, nil, nil)
}

// PruneResult is what a prune freed.
type PruneResult struct {
	Deleted int
	Freed   int64
}

// PruneDanglingImages removes untagged images that no container uses and
// that are older than the given number of hours (so a build that is still
// running isn't touched).
func (c *Client) PruneDanglingImages(ctx context.Context, olderThanHours int) (PruneResult, error) {
	f, _ := json.Marshal(map[string][]string{"dangling": {"true"}, "until": {strconv.Itoa(olderThanHours) + "h"}})
	var out struct {
		ImagesDeleted  []map[string]string
		SpaceReclaimed int64
	}
	err := c.doJSON(Long(ctx), http.MethodPost, "/images/prune", url.Values{"filters": {string(f)}}, nil, &out)
	n := 0
	for _, d := range out.ImagesDeleted {
		if d["Deleted"] != "" {
			n++
		}
	}
	return PruneResult{Deleted: n, Freed: out.SpaceReclaimed}, err
}

// PruneBuildCache shrinks the build cache to at most keepBytes, oldest and
// unused entries first. Cache in use by a running build is never removed.
func (c *Client) PruneBuildCache(ctx context.Context, keepBytes int64) (PruneResult, error) {
	k := strconv.FormatInt(max(keepBytes, 0), 10)
	// keep-storage is the name up to API 1.47; newer daemons call it
	// max-used-space. Docker ignores the one it doesn't know.
	q := url.Values{"keep-storage": {k}, "max-used-space": {k}}
	var out struct {
		CachesDeleted  []string
		SpaceReclaimed int64
	}
	err := c.doJSON(Long(ctx), http.MethodPost, "/build/prune", q, nil, &out)
	return PruneResult{Deleted: len(out.CachesDeleted), Freed: out.SpaceReclaimed}, err
}

// DiskUsage is the part of GET /system/df that cleanup reports on.
type DiskUsage struct {
	LayersSize int64
	Images     []ImageSummary
	BuildCache []struct {
		Size   int64
		InUse  bool
		Shared bool
	}
}

// DiskUsage asks Docker how much space images and build cache take. Volume
// sizes are left out on purpose: measuring them walks every file in every
// volume.
func (c *Client) DiskUsage(ctx context.Context) (*DiskUsage, error) {
	var out DiskUsage
	q := url.Values{"type": {"image", "build-cache"}}
	err := c.doJSON(Long(ctx), http.MethodGet, "/system/df", q, nil, &out)
	return &out, err
}

// ContainerImages returns the image IDs of all containers, stopped ones
// included.
func (c *Client) ContainerImages(ctx context.Context) (map[string]bool, error) {
	var out []struct {
		ImageID string `json:"ImageID"`
		Image   string `json:"Image"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}}, nil, &out); err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, ct := range out {
		ids[ct.ImageID] = true
		ids[ct.Image] = true
	}
	return ids, nil
}

// ServiceImages returns the image of every Swarm service, both its current
// spec and the previous one that a rollback would return to.
func (c *Client) ServiceImages(ctx context.Context) ([]string, error) {
	var out []struct {
		Spec struct {
			TaskTemplate struct {
				ContainerSpec struct{ Image string }
			}
		}
		PreviousSpec *struct {
			TaskTemplate struct {
				ContainerSpec struct{ Image string }
			}
		}
	}
	if err := c.doJSON(ctx, http.MethodGet, "/services", nil, nil, &out); err != nil {
		return nil, err
	}
	var imgs []string
	for _, s := range out {
		imgs = append(imgs, s.Spec.TaskTemplate.ContainerSpec.Image)
		if s.PreviousSpec != nil {
			imgs = append(imgs, s.PreviousSpec.TaskTemplate.ContainerSpec.Image)
		}
	}
	return imgs, nil
}
