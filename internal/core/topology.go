package core

import (
	"context"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cnaf/internal/docker"
)

// Dependent status, as the overview shows it.
const (
	StatusOK      = "ok"      // running in the master's current network
	StatusStopped = "stopped" // attached to the master, not running
	StatusStale   = "stale"   // running but cut off: attached to an old network
)

// DependentView is one container that uses a master's network.
type DependentView struct {
	Name     string `json:"name"`
	State    string `json:"state"`  // Docker's state: running, exited, ...
	Status   string `json:"status"` // ok, stopped, stale
	Reason   string `json:"reason,omitempty"`
	Template bool   `json:"template"`          // has an Unraid template, so CNAF can recreate it
	Compose  string `json:"compose,omitempty"` // compose project, when created by docker compose
}

// MasterView is one master and its dependents.
type MasterView struct {
	Name       string          `json:"name"`
	Found      bool            `json:"found"`
	ID         string          `json:"id,omitempty"` // short id
	State      string          `json:"state,omitempty"`
	Health     string          `json:"health,omitempty"`
	StartedAt  string          `json:"startedAt,omitempty"`
	Dependents []DependentView `json:"dependents"`
}

type template struct {
	Network     string `xml:"Network"`
	ExtraParams string `xml:"ExtraParams"`
}

// templateTargets reports whether a container's Unraid template names the
// master exactly as its network, the same rule as the engine's
// template_targets_master.
func templateTargets(dir, container, master string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "my-"+container+".xml"))
	if err != nil {
		return false
	}
	var t template
	if xml.Unmarshal(b, &t) != nil {
		return false
	}
	for _, w := range strings.Fields(t.Network + " " + t.ExtraParams) {
		w = strings.NewReplacer(`'`, "", `"`, "").Replace(w)
		w = strings.TrimPrefix(w, "--net=")
		w = strings.TrimPrefix(w, "--network=")
		if w == "container:"+master {
			return true
		}
	}
	return false
}

func hasTemplate(dir, container string) bool {
	_, err := os.Stat(filepath.Join(dir, "my-"+container+".xml"))
	return err == nil
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// Topology works out, for each master, which containers use its network and
// whether they are in its current one. It reads Docker only.
//
// Cut off is the list of containers whose network container is gone and
// that no master claims: no template names a master. CNAF cannot repair
// them, but they are shown, so they do not silently drop off the page.
func Topology(ctx context.Context, d *docker.Client, masters []string, templates string) (views []MasterView, cutOff []DependentView, err error) {
	all, err := d.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	claimed := map[string]bool{}
	byID := map[string]bool{}
	byName := map[string]bool{}
	for _, c := range all {
		byID[c.ID] = true
		byName[c.Name()] = true
	}
	isMaster := map[string]bool{}
	for _, m := range masters {
		isMaster[m] = true
	}

	views = make([]MasterView, 0, len(masters))
	for _, m := range masters {
		v := MasterView{Name: m, Dependents: []DependentView{}}
		md, err := d.Inspect(ctx, m)
		if errors.Is(err, docker.ErrNotFound) || errors.Is(err, docker.ErrNotAllowed) {
			// Not there, or a name Docker cannot have: shown as not found,
			// without taking the other masters down with it. Containers
			// left on its old network still belong to it when their
			// template names it (during an update the master is briefly
			// gone); the engine handles them when it starts.
			for _, c := range all {
				name := c.Name()
				mode := c.HostConfig.NetworkMode
				if isMaster[name] || !strings.HasPrefix(mode, "container:") || strings.HasSuffix(name, "-cnaf-old") {
					continue
				}
				target := strings.TrimPrefix(mode, "container:")
				if target != m && (byID[target] || byName[target] || idPrefixExists(all, target)) {
					continue
				}
				if target != m && !templateTargets(templates, name, m) {
					continue
				}
				v.Dependents = append(v.Dependents, DependentView{
					Name:     name,
					State:    c.State,
					Status:   StatusStale,
					Reason:   "the master is not running",
					Template: hasTemplate(templates, name),
					Compose:  c.Labels["com.docker.compose.project"],
				})
				claimed[name] = true
			}
			sortDependents(v.Dependents)
			views = append(views, v)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		v.Found = true
		v.ID = md.ID[:12]
		v.State = md.State.Status
		v.StartedAt = md.State.StartedAt
		if md.State.Health != nil {
			v.Health = md.State.Health.Status
		}
		masterStart := parseTime(md.State.StartedAt)

		for _, c := range all {
			name := c.Name()
			mode := c.HostConfig.NetworkMode
			// <name>-cnaf-old is the engine's backup during a recreate, not a
			// dependent of its own; the engine skips it too.
			if isMaster[name] || !strings.HasPrefix(mode, "container:") || strings.HasSuffix(name, "-cnaf-old") {
				continue
			}
			target := strings.TrimPrefix(mode, "container:")
			attached := target == md.ID || target == m ||
				(len(target) >= 12 && strings.HasPrefix(md.ID, target))
			gone := !attached && !byID[target] && !byName[target] && !idPrefixExists(all, target)
			// A container whose network target is gone only counts as this
			// master's when its template says so; it could belong to any
			// container that was removed.
			if !attached && !(gone && templateTargets(templates, name, m)) {
				continue
			}
			dv := DependentView{
				Name:     name,
				State:    c.State,
				Template: hasTemplate(templates, name),
				Compose:  c.Labels["com.docker.compose.project"],
			}
			switch {
			case !attached:
				dv.Status = StatusStale
				dv.Reason = "attached to a network that no longer exists"
			case c.State != "running":
				dv.Status = StatusStopped
			case !md.State.Running:
				dv.Status = StatusStale
				dv.Reason = "the master is not running"
			default:
				// Same rule as the engine's joined_current_namespace: a
				// plain restart of the master keeps its id but gives it a
				// new network, so a dependent started before it is cut off.
				dd, err := d.Inspect(ctx, c.ID)
				if errors.Is(err, docker.ErrNotFound) {
					// Removed since the list was made: during a recreate
					// the engine renames and removes containers.
					continue
				}
				if err != nil {
					return nil, nil, err
				}
				if parseTime(dd.State.StartedAt).After(masterStart) {
					dv.Status = StatusOK
				} else {
					dv.Status = StatusStale
					dv.Reason = "started before the master's current start"
				}
			}
			v.Dependents = append(v.Dependents, dv)
			claimed[name] = true
		}
		sortDependents(v.Dependents)
		views = append(views, v)
	}

	for _, c := range all {
		name := c.Name()
		mode := c.HostConfig.NetworkMode
		if claimed[name] || isMaster[name] || !strings.HasPrefix(mode, "container:") || strings.HasSuffix(name, "-cnaf-old") {
			continue
		}
		target := strings.TrimPrefix(mode, "container:")
		if byID[target] || byName[target] || idPrefixExists(all, target) {
			continue
		}
		cutOff = append(cutOff, DependentView{
			Name:     name,
			State:    c.State,
			Status:   StatusStale,
			Reason:   "its network container no longer exists",
			Template: hasTemplate(templates, name),
			Compose:  c.Labels["com.docker.compose.project"],
		})
	}
	sortDependents(cutOff)
	if cutOff == nil {
		cutOff = []DependentView{}
	}
	return views, cutOff, nil
}

func sortDependents(d []DependentView) {
	sort.Slice(d, func(i, j int) bool {
		return strings.ToLower(d[i].Name) < strings.ToLower(d[j].Name)
	})
}

func idPrefixExists(all []docker.ContainerSummary, p string) bool {
	if len(p) < 12 {
		return false
	}
	for _, c := range all {
		if strings.HasPrefix(c.ID, p) {
			return true
		}
	}
	return false
}
