package daemon

import "sort"

// leaseCandidate is a GPU that a lease request could take: one that matches
// the requested model.
type leaseCandidate struct {
	gpu int
	// numa is nil when the kernel reports no NUMA node for the GPU.
	numa *int
	free bool
}

// pickLeaseGPUs picks count of the free candidates, or returns nil when fewer
// are free. If one NUMA node can hold the whole lease, it takes the node with
// the fewest free GPUs that still fits, which keeps larger blocks free for
// larger leases. Otherwise it spans the fewest NUMA nodes by taking the nodes
// with the most free GPUs first. Within a node it takes the lowest indexes.
// GPUs without a NUMA node count as one node. Ties go to the node that holds
// the lowest GPU index.
func pickLeaseGPUs(candidates []leaseCandidate, count int) []int {
	const noNUMA = -1
	groups := make(map[int][]int)
	for _, candidate := range candidates {
		if !candidate.free {
			continue
		}
		node := noNUMA
		if candidate.numa != nil {
			node = *candidate.numa
		}
		groups[node] = append(groups[node], candidate.gpu)
	}
	free := 0
	ordered := make([][]int, 0, len(groups))
	for _, gpus := range groups {
		sort.Ints(gpus)
		free += len(gpus)
		ordered = append(ordered, gpus)
	}
	if count < 1 || free < count {
		return nil
	}
	sort.Slice(ordered, func(i, j int) bool {
		left, right := ordered[i], ordered[j]
		leftFits, rightFits := len(left) >= count, len(right) >= count
		switch {
		case leftFits != rightFits:
			return leftFits
		case len(left) != len(right):
			// Among nodes that fit, the smallest; among nodes that do not,
			// the largest.
			return (len(left) < len(right)) == leftFits
		default:
			return left[0] < right[0]
		}
	})
	picked := make([]int, 0, count)
	for _, gpus := range ordered {
		take := min(len(gpus), count-len(picked))
		picked = append(picked, gpus[:take]...)
		if len(picked) == count {
			break
		}
	}
	sort.Ints(picked)
	return picked
}
