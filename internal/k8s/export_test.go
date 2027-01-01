package k8s

import "slices"

// WorkloadResources returns the names of the resources the guard lists, sorted.
func WorkloadResources() []string {
	var names []string
	for _, w := range workloads {
		names = append(names, w.Resource)
	}
	slices.Sort(names)
	return names
}
