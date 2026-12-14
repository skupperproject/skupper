package site

import (
	"cmp"
	"slices"

	kubelabels "k8s.io/apimachinery/pkg/labels"
)

// PodSubscription identifies a namespace and selector to watch for Pod changes.
type PodSubscription struct {
	Namespace string
	Selector  string
}

func PodSubscriptions(s Snapshot) []PodSubscription {
	live := false
	for _, definition := range s.Sites {
		live = live || definition.DeletionTimestamp == nil
	}
	if !s.Controlled || !live {
		return nil
	}
	queries := map[PodSubscription]bool{}
	add := func(namespace, selector string) {
		parsed, err := kubelabels.Parse(selector)
		if err == nil && !parsed.Empty() {
			queries[PodSubscription{Namespace: namespace, Selector: parsed.String()}] = true
		}
	}
	add(s.Namespace, "skupper.io/component=router,skupper.io/type=site")
	for _, connector := range s.Connectors {
		if connector.Spec.Host == "" && connector.Spec.Selector != "" {
			add(s.Namespace, connector.Spec.Selector)
		}
	}
	for _, attached := range s.Attached {
		if attached.Spec.SiteNamespace != s.Namespace || !s.SourcesControlled[attached.Namespace] {
			continue
		}
		for _, binding := range s.Bindings {
			if binding.Name == attached.Name && binding.Spec.ConnectorNamespace == attached.Namespace {
				add(attached.Namespace, attached.Spec.Selector)
				break
			}
		}
	}
	result := make([]PodSubscription, 0, len(queries))
	for query := range queries {
		result = append(result, query)
	}
	slices.SortFunc(result, func(a, b PodSubscription) int {
		if order := cmp.Compare(a.Namespace, b.Namespace); order != 0 {
			return order
		}
		return cmp.Compare(a.Selector, b.Selector)
	})
	return result
}
