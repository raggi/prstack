package prstack

import (
	"errors"
	"fmt"
	"regexp"
)

// IdentityMode selects how local commits are reconciled with pull requests.
type IdentityMode uint8

const (
	// IdentityChangeID requires a valid, unique Change-Id trailer on every
	// commit and matches PRs only by manifest Change-Id or Change-Id-derived
	// branch name. This is the zero value and default mode for [Load].
	IdentityChangeID IdentityMode = iota

	// IdentityMatching enables reconciliation without Change-Id trailers
	// using manifest patch-id, branch name, local amend history, singleton
	// stack, and title-and-author heuristics. Callers should inspect
	// [StackEntry.Flagged] before calling [Stack.Sync].
	IdentityMatching
)

var (
	// ErrMissingChangeID reports that a commit has no Change-Id trailer.
	ErrMissingChangeID = errors.New("missing Change-Id")
	// ErrInvalidChangeID reports that a Change-Id is not "I" followed by 40 hex digits.
	ErrInvalidChangeID = errors.New("invalid Change-Id")
	// ErrDuplicateChangeID reports that multiple commits or PRs share a Change-Id.
	ErrDuplicateChangeID = errors.New("duplicate Change-Id")
)

var changeIDValueRe = regexp.MustCompile(`(?i)^I[0-9a-f]{40}$`)

func (mode IdentityMode) validate() error {
	if mode != IdentityChangeID && mode != IdentityMatching {
		return fmt.Errorf("unknown identity mode %d", mode)
	}
	return nil
}

func validateCommitIdentities(commits []Commit, mode IdentityMode) error {
	if err := mode.validate(); err != nil {
		return err
	}
	if mode == IdentityMatching {
		return nil
	}
	seen := make(map[string]int)
	for i, c := range commits {
		label := fmt.Sprintf("commit %d (%s %q)", i+1, shortSHA(c.SHA), c.Title)
		if c.ChangeID == "" {
			return fmt.Errorf("%s: %w; IdentityChangeID requires a Change-Id trailer on every commit", label, ErrMissingChangeID)
		}
		if !changeIDValueRe.MatchString(c.ChangeID) {
			return fmt.Errorf("%s: %w %q", label, ErrInvalidChangeID, c.ChangeID)
		}
		if first, ok := seen[c.ChangeID]; ok {
			return fmt.Errorf("%s: %w %s, also used by commit %d", label, ErrDuplicateChangeID, c.ChangeID, first)
		}
		seen[c.ChangeID] = i + 1
	}
	return nil
}

func (s *Stack) validateIdentity() error {
	commits := make([]Commit, len(s.Entries))
	for i, e := range s.Entries {
		commits[i] = e.Commit
	}
	return validateCommitIdentities(commits, s.identity)
}

func reconcileByChangeID(commits []Commit, prefix, base string, prs map[string]prRecord) (*Stack, error) {
	if err := validateCommitIdentities(commits, IdentityChangeID); err != nil {
		return nil, err
	}
	entries := make([]StackEntry, len(commits))
	used := make(map[string]bool)
	for i, c := range commits {
		e := StackEntry{Idx: i + 1, Commit: c, Branch: branchName(prefix, c), MatchReason: MatchNew}
		var active, inactive []string
		for _, br := range sortedBranches(prs) {
			r := prs[br]
			if r.Man == nil || r.Man.ChangeID != c.ChangeID {
				continue
			}
			if r.PR.State == PRStateOpen || r.PR.State == PRStateDraft {
				active = append(active, br)
			} else {
				inactive = append(inactive, br)
			}
		}
		candidates := active
		if len(candidates) == 0 {
			candidates = inactive
		}
		if len(candidates) > 1 {
			return nil, fmt.Errorf("%w %s in PR branches %v", ErrDuplicateChangeID, c.ChangeID, candidates)
		}
		if len(candidates) == 1 {
			e.Branch = candidates[0]
			e.PR = prInfoFromJSON(prs[e.Branch].PR)
			e.MatchReason = MatchChangeID
		} else if r, ok := prs[e.Branch]; ok {
			if r.Man != nil && r.Man.ChangeID != "" {
				return nil, fmt.Errorf("branch %s belongs to Change-Id %s, not %s", e.Branch, r.Man.ChangeID, c.ChangeID)
			}
			e.PR = prInfoFromJSON(r.PR)
			e.MatchReason = MatchBranchName
		}
		if used[e.Branch] {
			return nil, fmt.Errorf("Change-Id-derived branch name collision: %s", e.Branch)
		}
		used[e.Branch] = true
		entries[i] = e
	}
	stack := stackFromEntries(entries, prefix, base, prs, used)
	stack.identity = IdentityChangeID
	return stack, nil
}
