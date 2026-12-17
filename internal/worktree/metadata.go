package worktree

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

type integrationRef struct {
	name string
	head string
}

type branchPolicy struct {
	protected map[string]bool
	checkouts map[string]int
}

type reachability struct {
	remote, durable bool
	witnesses       []string
	err             error
}

func (r reachability) merged(branch string) bool {
	for _, ref := range r.witnesses {
		if ref != "refs/heads/"+branch {
			return true
		}
	}
	return false
}

type repoMetadata struct {
	policy     branchPolicy
	reach      map[string]reachability
	commits    map[string]time.Time
	stashHeads map[string]bool
	stashNames map[string]bool
	stashErr   string
	commitErr  error
}

func integrationRefs(ctx context.Context, common string) ([]integrationRef, map[string]bool, error) {
	protected := map[string]bool{"main": true, "master": true}
	names := []string{"refs/remotes/origin/main", "refs/remotes/origin/master", "refs/heads/main", "refs/heads/master"}
	var originHead string
	out, err := git(ctx, common, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
	switch {
	case err == nil:
		originHead = strings.TrimSuffix(out, "\n")
		if branch, ok := strings.CutPrefix(originHead, "refs/remotes/origin/"); ok {
			protected[branch] = true
		} else if branch, ok := strings.CutPrefix(originHead, "refs/heads/"); ok {
			protected[branch] = true
		}
		names = append([]string{originHead}, names...)
	case !gitExit(err, 1):
		return nil, nil, err
	}

	out, err = git(ctx, common, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)",
		"--", "refs/heads", "refs/remotes")
	if err != nil {
		return nil, nil, err
	}
	oids := map[string]string{}
	symrefs := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		parts := strings.Split(line, "\x00")
		if len(parts) != 3 {
			continue
		}
		name, head, sym := parts[0], parts[1], parts[2]
		if sym != "" {
			symrefs[name] = sym
		} else if oid(head) {
			oids[name] = head
		}
	}
	resolve := func(name string) (string, string, bool) {
		visited := map[string]bool{}
		for cur := name; !visited[cur]; {
			visited[cur] = true
			if next, ok := symrefs[cur]; ok {
				cur = next
				continue
			}
			head := oids[cur]
			return cur, head, head != ""
		}
		return "", "", false
	}
	var candidates []integrationRef
	seen := map[string]bool{}
	for _, name := range names {
		resolved, head, ok := resolve(name)
		if !ok {
			continue
		}
		if branch, ok := strings.CutPrefix(resolved, "refs/heads/"); ok {
			protected[branch] = true
		} else if name == originHead {
			if branch, ok := strings.CutPrefix(resolved, "refs/remotes/origin/"); ok {
				protected[branch] = true
			}
		}
		if seen[resolved] {
			continue
		}
		seen[resolved] = true
		candidates = append(candidates, integrationRef{name: resolved, head: head})
	}
	return candidates, protected, nil
}

func ancestry(ctx context.Context, common, head string, refs []integrationRef) ([]string, error) {
	var witnesses []string
	isAncestor := map[string]bool{}
	for _, ref := range refs {
		merged, cached := isAncestor[ref.head]
		if !cached {
			_, err := git(ctx, common, "merge-base", "--is-ancestor", head, ref.head)
			if err != nil && !gitExit(err, 1) {
				return nil, err
			}
			merged = err == nil
			isAncestor[ref.head] = merged
		}
		if merged {
			witnesses = append(witnesses, ref.name)
		}
	}
	return witnesses, nil
}

func readReachability(ctx context.Context, common, head string, refs []integrationRef) reachability {
	var r reachability
	r.witnesses, r.err = ancestry(ctx, common, head, refs)
	if r.err != nil {
		return r
	}
	out, err := git(ctx, common, "for-each-ref", "--contains="+head, "--format=%(refname)%00%(symref)",
		"--", "refs/heads", "refs/remotes")
	if err != nil {
		r.err = err
		return r
	}
	for line := range strings.SplitSeq(out, "\n") {
		ref, symlink, ok := strings.Cut(line, "\x00")
		if !ok || symlink != "" {
			continue
		}
		switch {
		case strings.HasPrefix(ref, "refs/remotes/"):
			r.remote, r.durable = true, true
		case strings.HasPrefix(ref, "refs/heads/"):
			r.durable = true
		}
	}
	return r
}

func readStashes(ctx context.Context, common string, m *repoMetadata) {
	_, err := git(ctx, common, "rev-parse", "--verify", "--quiet", "refs/stash")
	if err != nil {
		if !gitExit(err, 1) {
			m.stashErr = "cannot verify stash ref"
		}
		return
	}
	out, err := git(ctx, common, "log", "-g", "--format=%P%x00%gs", "refs/stash", "--")
	if err != nil || out == "" {
		m.stashErr = "cannot inspect stash reflog"
		return
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
		parents, subject, ok := strings.Cut(line, "\x00")
		fields := strings.Fields(parents)
		hasHead := ok && len(fields) > 0 && oid(fields[0])
		branch := stashBranch(subject)
		if hasHead {
			m.stashHeads[fields[0]] = true
		}
		if branch != "" {
			m.stashNames[branch] = true
		}
		if !hasHead && branch == "" {
			m.stashErr = "unattributed stash"
		}
	}
}

func stashBranch(subject string) string {
	name, ok := strings.CutPrefix(subject, "WIP on ")
	if !ok {
		name, ok = strings.CutPrefix(subject, "On ")
	}
	if !ok {
		return ""
	}
	branch, _, ok := strings.Cut(name, ":")
	if !ok || branch == "(no branch)" {
		return ""
	}
	return branch
}

func readMetadata(ctx context.Context, common string, entries, candidates []registryEntry) repoMetadata {
	m := repoMetadata{
		policy: branchPolicy{checkouts: map[string]int{}}, reach: map[string]reachability{},
		commits: map[string]time.Time{}, stashHeads: map[string]bool{}, stashNames: map[string]bool{},
	}
	for _, entry := range entries {
		if entry.Branch != "" {
			m.policy.checkouts[entry.Branch]++
		}
	}
	var heads []string
	seen := map[string]bool{}
	for _, entry := range candidates {
		head := entry.Head
		if oid(head) && !unborn(head) && !seen[head] {
			heads = append(heads, head)
			seen[head] = true
		}
	}
	if len(candidates) == 0 {
		return m
	}
	refs, protected, err := integrationRefs(ctx, common)
	m.policy.protected = protected
	if err != nil {
		for _, head := range heads {
			m.reach[head] = reachability{err: err}
		}
	} else if len(heads) > 0 {
		results := make([]reachability, len(heads))
		computed := make([]bool, len(heads))
		var wg sync.WaitGroup
		jobs := make(chan int)
		for range min(scanWorkers(), len(heads)) {
			wg.Go(func() {
				for i := range jobs {
					results[i] = readReachability(ctx, common, heads[i], refs)
					computed[i] = true
				}
			})
		}
	dispatch:
		for i := range heads {
			select {
			case <-ctx.Done():
				break dispatch
			case jobs <- i:
			}
		}
		close(jobs)
		wg.Wait()
		for i, head := range heads {
			if !computed[i] {
				reachErr := ctx.Err()
				if reachErr == nil {
					reachErr = context.DeadlineExceeded
				}
				m.reach[head] = reachability{err: reachErr}
				continue
			}
			m.reach[head] = results[i]
		}
	}
	readStashes(ctx, common, &m)
	if len(heads) == 0 {
		return m
	}
	args := []string{"log", "--no-walk", "--format=%H%x00%ct"}
	out, err := git(ctx, common, append(append(args, heads...), "--")...)
	m.commitErr = err
	for line := range strings.SplitSeq(out, "\n") {
		head, value, ok := strings.Cut(line, "\x00")
		seconds, err := strconv.ParseInt(value, 10, 64)
		if ok && err == nil && seen[head] {
			m.commits[head] = time.Unix(seconds, 0)
		}
	}
	if m.commitErr == nil && len(m.commits) != len(heads) {
		m.commitErr = fmt.Errorf("incomplete Git commit timestamps")
	}
	return m
}
