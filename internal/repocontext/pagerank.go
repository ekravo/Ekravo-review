package repocontext

import (
	"context"
	"sort"
)

// prEdge is one precomputed out-edge of the file graph.
type prEdge struct {
	to int
	w  float64
}

// pageRank runs a personalized PageRank over the file graph. personalization
// carries mass on the PR's changed files; a small uniform floor keeps an
// isolated but important entry point from disappearing.
func (ix *Index) pageRank(personalization map[int]float64, iterations int) []float64 {
	return ix.pageRankContext(context.Background(), personalization, iterations)
}

// pageRankContext is pageRank with cancellation. The graph is static for an
// index, so adjacency and out-edge weights are precomputed once and each
// iteration walks only the edges that exist instead of rescanning every node.
func (ix *Index) pageRankContext(ctx context.Context, personalization map[int]float64, iterations int) []float64 {
	if ctx == nil {
		ctx = context.Background()
	}
	n := len(ix.Files)
	if n == 0 {
		return nil
	}
	if iterations <= 0 {
		iterations = 20
	}
	const damping = 0.85

	personal := make([]float64, n)
	total := 0.0
	for i, v := range personalization {
		if i >= 0 && i < n && v > 0 {
			personal[i] += v
			total += v
		}
	}
	if total == 0 {
		for i := range personal {
			personal[i] = 1 / float64(n)
		}
	} else {
		for i := range personal {
			personal[i] = 0.9*personal[i]/total + 0.1/float64(n)
		}
	}

	adj, outSum, dangling := ix.precomputeEdges(n)

	rank := append([]float64(nil), personal...)
	next := make([]float64, n)
	for it := 0; it < iterations; it++ {
		if err := ctx.Err(); err != nil {
			return rank
		}
		for i := range next {
			next[i] = 0
		}
		danglingMass := 0.0
		for _, i := range dangling {
			danglingMass += rank[i]
		}
		for i := 0; i < n; i++ {
			edges := adj[i]
			if len(edges) == 0 || outSum[i] <= 0 {
				continue
			}
			base := damping * rank[i] / outSum[i]
			for _, e := range edges {
				next[e.to] += base * e.w
			}
		}
		for i := 0; i < n; i++ {
			next[i] += (1-damping)*personal[i] + damping*danglingMass*personal[i]
		}
		rank, next = next, rank
	}
	return rank
}

// precomputeEdges flattens the graph into sorted adjacency lists plus the
// total out-weight of each node and the list of dangling nodes. Sorting makes
// the floating-point accumulation order deterministic across runs.
func (ix *Index) precomputeEdges(n int) ([][]prEdge, []float64, []int) {
	adj := make([][]prEdge, n)
	outSum := make([]float64, n)
	dangling := make([]int, 0, 8)
	if len(ix.graph) == 0 {
		for i := 0; i < n; i++ {
			dangling = append(dangling, i)
		}
		return adj, outSum, dangling
	}
	all := make([]prEdge, 0, 16)
	for i := 0; i < n; i++ {
		out := ix.graph[i]
		if len(out) == 0 {
			dangling = append(dangling, i)
			continue
		}
		all = all[:0]
		for to, w := range out {
			all = append(all, prEdge{to: to, w: w})
		}
		sort.Slice(all, func(a, b int) bool { return all[a].to < all[b].to })
		// The weight sum intentionally includes targets outside the index, so
		// a partially built graph normalizes exactly like the original loop.
		sum := 0.0
		edges := make([]prEdge, 0, len(all))
		for _, e := range all {
			sum += e.w
			if e.to >= 0 && e.to < n {
				edges = append(edges, e)
			}
		}
		if sum <= 0 {
			dangling = append(dangling, i)
			continue
		}
		adj[i] = edges
		outSum[i] = sum
	}
	return adj, outSum, dangling
}
