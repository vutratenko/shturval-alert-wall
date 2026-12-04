package authorization

import (
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/aggregate"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
	"github.com/vutratenko/shturval-alert-wall/internal/mood"
)

type Projector struct {
	Thresholds  mood.Thresholds
	GroupWindow time.Duration
}

func (p Projector) Snapshot(raw model.Snapshot, a Access) model.Snapshot {
	fetches := make([]aggregate.ClusterFetch, 0)
	type key struct{ source, cluster string }
	buckets := map[key]int{}
	for _, row := range raw.Clusters {
		add := func(cluster string) *aggregate.ClusterFetch {
			if cluster == "" {
				cluster = "unknown"
			}
			k := key{row.Source, cluster}
			i, ok := buckets[k]
			if !ok {
				i = len(fetches)
				buckets[k] = i
				fetches = append(fetches, aggregate.ClusterFetch{Name: cluster, Source: row.Source, Reachable: row.Reachable})
			}
			return &fetches[i]
		}
		for _, alert := range row.Alerts {
			if !a.CanRead(alert) {
				continue
			}
			f := add(alert.Labels["cluster"])
			alert.Cluster, alert.Namespace = f.Name, alert.Labels["namespace"]
			alert.CanSilence = raw.Silence && a.CanSilence(alert)
			f.Alerts = append(f.Alerts, alert)
		}
		for _, alert := range row.Silenced {
			if !a.CanRead(alert.Alert) {
				continue
			}
			f := add(alert.Labels["cluster"])
			alert.Cluster, alert.Namespace = f.Name, alert.Labels["namespace"]
			refs := make([]model.SilenceRef, 0)
			for _, ref := range alert.Silences {
				if raw.Silence && a.CanSilence(alert.Alert) && a.CanExpire(ref.Matchers) {
					// Limit shared silence metadata to the caller's own alert.
					refs = append(refs, model.SilenceRef{ID: ref.ID, EndsAt: ref.EndsAt})
				}
			}
			alert.Silences = refs
			f.Silenced = append(f.Silenced, alert)
		}
	}
	// Scope grants identify clusters even when no alerts are firing there.
	names := make(map[string]int)
	for _, row := range fetches {
		names[row.Name]++
	}
	for _, scope := range a.Read {
		if scope.Cluster != "" && names[scope.Cluster] == 0 {
			names[scope.Cluster]++
			fetches = append(fetches, aggregate.ClusterFetch{Name: scope.Cluster, Reachable: true})
		}
	}
	for i := range fetches {
		if names[fetches[i].Name] > 1 {
			fetches[i].Name += " (" + fetches[i].Source + ")"
		}
	}
	out := aggregate.Build(fetches, raw.GeneratedAt, p.Thresholds, p.GroupWindow, "")
	out.Silence = raw.Silence && len(a.Silence) > 0
	return out
}

// Diff excludes collector health transitions. The presence of an alert row is
// insufficient to tell whether a cluster disappeared or its last alert resolved.
func Diff(previous, current model.Snapshot) []aggregate.Event {
	events := aggregate.Diff(previous, current)
	out := events[:0]
	for _, event := range events {
		if event.Type != "cluster.down" && event.Type != "cluster.up" {
			out = append(out, event)
		}
	}
	return out
}
