package daemon

import (
	"slices"
	"testing"
)

func TestPickLeaseGPUs(t *testing.T) {
	numa := func(node int) *int { return &node }
	// free builds candidates from "<numa node>: gpu indexes"; node -1 means
	// the kernel reports no NUMA node.
	free := func(byNode map[int][]int) []leaseCandidate {
		var out []leaseCandidate
		for node, gpus := range byNode {
			for _, gpu := range gpus {
				candidate := leaseCandidate{gpu: gpu, free: true}
				if node >= 0 {
					candidate.numa = numa(node)
				}
				out = append(out, candidate)
			}
		}
		return out
	}
	tests := []struct {
		name       string
		candidates []leaseCandidate
		count      int
		want       []int
	}{
		{name: "best fit takes the numa node with the fewest free gpus that still fits",
			candidates: free(map[int][]int{0: {0, 1, 2, 3}, 1: {4, 5}}), count: 2, want: []int{4, 5}},
		{name: "a node that is too small is passed over",
			candidates: free(map[int][]int{0: {0, 1, 2, 3}, 1: {4}}), count: 2, want: []int{0, 1}},
		{name: "lowest indexes first within a node",
			candidates: free(map[int][]int{0: {3, 1, 2, 0}}), count: 2, want: []int{0, 1}},
		{name: "equal nodes tie on the lowest gpu index",
			candidates: free(map[int][]int{1: {4, 5}, 0: {0, 1}}), count: 1, want: []int{0}},
		{name: "spanning takes the larger node first",
			candidates: free(map[int][]int{0: {0, 1}, 1: {4, 5, 6}}), count: 4, want: []int{0, 4, 5, 6}},
		{name: "spanning uses the fewest nodes",
			candidates: free(map[int][]int{0: {0}, 1: {4, 5, 6}, 2: {8, 9, 10}}), count: 5, want: []int{4, 5, 6, 8, 9}},
		{name: "gpus without a numa node form one group",
			candidates: free(map[int][]int{-1: {0, 1, 2}, 0: {4, 5, 6, 7}}), count: 3, want: []int{0, 1, 2}},
		{name: "no numa information at all picks the lowest indexes",
			candidates: free(map[int][]int{-1: {5, 2, 7, 0}}), count: 2, want: []int{0, 2}},
		{name: "busy candidates are not picked",
			candidates: append(free(map[int][]int{0: {1, 3}}), leaseCandidate{gpu: 0, numa: numa(0)}, leaseCandidate{gpu: 2, numa: numa(0)}),
			count:      2, want: []int{1, 3}},
		{name: "too few free gpus picks nothing",
			candidates: free(map[int][]int{0: {0}, 1: {4}}), count: 3},
		{name: "exactly enough across nodes",
			candidates: free(map[int][]int{0: {0}, 1: {4}}), count: 2, want: []int{0, 4}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := pickLeaseGPUs(test.candidates, test.count); !slices.Equal(got, test.want) {
				t.Fatalf("picked %v, want %v", got, test.want)
			}
		})
	}
}
