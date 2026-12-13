// Package projection owns immutable uploads, consecutive journal transactions,
// stable entry identities, and bounded idempotent receipts for one environment.
package projection

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/ignore"
	"github.com/sudosylabs/execenv/internal/content"
	"github.com/sudosylabs/execenv/internal/tree"
)

const retainedReceipts = 65536
const retainedUploads = 512

type Node struct {
	Identity string
	EntryID  string
	Kind     execenv.ProjectionKind
	Version  execenv.Version
	// Content names a file's body in the content store.
	Content content.Blob
}

type upload struct {
	reference execenv.ContentReference
	blob      content.Blob
	expires   time.Time
}
type receipt struct {
	digest [32]byte
	value  execenv.ProjectionReceipt
}

// State is serialized by its owning environment, across all connections.
// Commit callbacks must atomically install the supplied disk mutations while
// holding the backend's guest-write barrier. Memory commits need no disk I/O.
type State struct {
	initialized bool
	nodes       map[string]Node
	entryIDs    map[string]struct{}
	cursor      uint64
	hostCursor  uint64
	uploads     map[string]upload
	// seeding is set while an initialization resolves its entries, the only
	// time a reference may name a seeded body.
	seeding             bool
	receipts            map[string]receipt
	proofs              map[uint64]observationProof
	observationBindings map[uint64][32]byte
	ignore              *ignore.Rules
}

func New() *State {
	return &State{nodes: make(map[string]Node), uploads: make(map[string]upload), receipts: make(map[string]receipt), proofs: make(map[uint64]observationProof), observationBindings: make(map[uint64][32]byte)}
}
func (s *State) Initialized() bool  { return s.initialized }
func (s *State) Cursor() uint64     { return s.cursor }
func (s *State) HostCursor() uint64 { return s.hostCursor }

// Ignore returns the epoch's ignore rules, or nil to observe everything.
func (s *State) Ignore() *ignore.Rules { return s.ignore }

// Put copies bounded bytes and generates an unguessable, single-purpose handle.
// The environment's fence check binds this store to its exact host/grant/epoch.
// Put registers a body already in the content store and returns the
// reference a projection names it by. It expires unconsumed after five
// minutes; at most retainedUploads are held at once.
func (s *State) Put(blob content.Blob) (execenv.ContentReference, error) {
	for id, u := range s.uploads {
		if !time.Now().Before(u.expires) {
			delete(s.uploads, id)
		}
	}
	if len(s.uploads) >= retainedUploads {
		return execenv.ContentReference{}, execenv.ErrTooLarge
	}
	ref := execenv.ContentReference{TransferID: rand.Text(), Size: blob.Size, Digest: blob.Digest}
	s.uploads[ref.TransferID] = upload{reference: ref, blob: blob, expires: time.Now().Add(5 * time.Minute)}
	return ref, nil
}

// Live adds the digest of every body the projection still needs to live:
// unconsumed uploads. It forgets expired references and returns the
// earliest remaining expiry, or zero when no uploads are outstanding.
func (s *State) Live(live map[string]bool) time.Time {
	now := time.Now()
	var next time.Time
	for id, u := range s.uploads {
		if !now.Before(u.expires) {
			delete(s.uploads, id)
			continue
		}
		live[u.blob.Digest] = true
		if next.IsZero() || u.expires.Before(next) {
			next = u.expires
		}
	}
	return next
}

func (s *State) content(ref *execenv.ContentReference) (content.Blob, error) {
	if ref == nil {
		return content.Blob{}, execenv.ErrInvalid
	}
	if ref.TransferID == "" && s.seeding {
		// A seeded body: the workspace already holds it. Initialization's
		// commit checks that it does.
		return content.Blob{Digest: ref.Digest, Size: ref.Size}, nil
	}
	upload, ok := s.uploads[ref.TransferID]
	if !ok || upload.reference != *ref || !time.Now().Before(upload.expires) {
		return content.Blob{}, execenv.ErrConflict
	}
	return upload.blob, nil
}

func (s *State) replay(id string, digest [32]byte) (execenv.ProjectionReceipt, bool, error) {
	old, ok := s.receipts[id]
	if !ok {
		return execenv.ProjectionReceipt{}, false, nil
	}
	if old.digest != digest {
		return execenv.ProjectionReceipt{}, true, execenv.ErrConflict
	}
	return cloneReceipt(old.value), true, nil
}

// ReplayApply checks an existing receipt without consulting the workspace.
func (s *State) ReplayApply(request execenv.ProjectionApply) (execenv.ProjectionReceipt, bool, error) {
	if _, ok := s.receipts[request.MutationID]; !ok {
		return execenv.ProjectionReceipt{}, false, nil
	}
	if err := execenv.ValidateProjectionApply(request); err != nil {
		return execenv.ProjectionReceipt{}, true, err
	}
	return s.replay(request.MutationID, applyDigest(request))
}

func applyDigest(request execenv.ProjectionApply) [32]byte {
	raw, _ := json.Marshal(request)
	return sha256.Sum256(append([]byte("apply:"), raw...))
}
func (s *State) remember(id string, digest [32]byte, value execenv.ProjectionReceipt) {
	s.receipts[id] = receipt{digest: digest, value: cloneReceipt(value)}
}

func cloneReceipt(value execenv.ProjectionReceipt) execenv.ProjectionReceipt {
	value.Discarded = slices.Clone(value.Discarded)
	return value
}
func (s *State) consume(refs []*execenv.ContentReference) {
	for _, ref := range refs {
		if ref != nil {
			delete(s.uploads, ref.TransferID)
		}
	}
}

func (s *State) Initialize(request execenv.ProjectionInitialization, commit func(tree.Tree) error) (execenv.ProjectionReceipt, error) {
	if err := execenv.ValidateProjectionInitialization(request); err != nil {
		return execenv.ProjectionReceipt{}, err
	}
	s.seeding = true
	defer func() { s.seeding = false }()
	raw, _ := json.Marshal(request)
	digest := sha256.Sum256(append([]byte("initialize:"), raw...))
	if old, ok, err := s.replay(request.MutationID, digest); ok {
		return old, err
	}
	if len(s.receipts) >= retainedReceipts {
		return execenv.ProjectionReceipt{}, execenv.ErrTooLarge
	}
	if s.initialized || s.hostCursor != 0 {
		return execenv.ProjectionReceipt{}, execenv.ErrConflict
	}
	next := workingTree[Node]{nodes: make(map[string]Node, len(request.Entries))}
	ids := make(map[string]struct{}, len(request.Entries))
	refs := make([]*execenv.ContentReference, 0, len(request.Entries))
	disk := make(tree.Tree, 0, len(request.Entries))
	for _, entry := range request.Entries {
		mutation := execenv.ProjectionMutation{Operation: execenv.ProjectionCreate, EntryID: entry.EntryID, Kind: entry.Kind, Path: entry.Path, ResultingContentVersion: entry.ContentVersion, Content: entry.Content}
		if _, err := s.applyOne(&next, ids, mutation, nil, false); err != nil {
			return execenv.ProjectionReceipt{}, err
		}
		refs = append(refs, entry.Content)
		node := next.nodes[entry.Path]
		disk = append(disk, tree.Item{Path: entry.Path, Kind: nodeKind(node.Kind), Version: node.Version, Content: node.Content})
	}
	var rules *ignore.Rules
	if request.Ignore != nil {
		var err error
		if rules, err = ignore.New(request.Ignore.File, request.Ignore.Fallback); err != nil {
			return execenv.ProjectionReceipt{}, execenv.ErrInvalid
		}
	}
	if err := commit(disk); err != nil {
		return execenv.ProjectionReceipt{}, err
	}
	s.ignore = rules
	s.initialized = true
	s.nodes, s.entryIDs = next.nodes, ids
	s.cursor = request.WorkspaceCursor
	value := execenv.ProjectionReceipt{Fence: request.Fence, MutationID: request.MutationID, AppliedWorkspaceCursor: s.cursor, HostCursor: s.hostCursor}
	s.consume(refs)
	s.remember(request.MutationID, digest, value)
	return value, nil
}

func (s *State) Apply(request execenv.ProjectionApply, commit func(Plan) error) (execenv.ProjectionReceipt, error) {
	if err := execenv.ValidateProjectionApply(request); err != nil {
		return execenv.ProjectionReceipt{}, err
	}
	digest := applyDigest(request)
	if old, ok, err := s.replay(request.MutationID, digest); ok {
		return old, err
	}
	if len(s.receipts) >= retainedReceipts {
		return execenv.ProjectionReceipt{}, execenv.ErrTooLarge
	}
	if !s.initialized || request.FromWorkspaceCursor != s.cursor || request.ExpectedHostCursor != s.hostCursor {
		return execenv.ProjectionReceipt{}, execenv.ErrConflict
	}
	next := workingTree[Node]{nodes: maps.Clone(s.nodes)}
	ids := maps.Clone(s.entryIDs)
	plan := Plan{before: s.nodes, steps: make([]step, 0, len(request.Mutations)), result: &planResult{}}
	refs := make([]*execenv.ContentReference, 0, len(request.Mutations))
	for index, mutation := range request.Mutations {
		var proof *observationProof
		if registered, ok := s.proofs[mutation.JournalCursor]; ok {
			proof = &registered
		}
		delta, err := s.applyOne(&next, ids, mutation, proof, proof != nil && superseded(request.Mutations, index))
		if err != nil {
			return execenv.ProjectionReceipt{}, err
		}
		refs = append(refs, mutation.Content)
		plan.steps = append(plan.steps, delta)
	}
	if err := commit(plan); err != nil {
		return execenv.ProjectionReceipt{}, err
	}
	s.nodes, s.entryIDs = next.nodes, ids
	// A committed echo needs only the confirmation digest for exact
	// retries. Its identity is now in the baseline or has been removed.
	for _, delta := range plan.steps {
		if delta.echo {
			delete(s.proofs, delta.cursor)
		}
	}
	s.cursor = request.ThroughWorkspaceCursor
	value := execenv.ProjectionReceipt{Fence: request.Fence, MutationID: request.MutationID, AppliedWorkspaceCursor: s.cursor, HostCursor: s.hostCursor, Discarded: plan.result.discarded}
	s.consume(refs)
	s.remember(request.MutationID, digest, value)
	return value, nil
}

// applyOne validates a logical change and describes its physical effect
// once. Preparation reuses this same delta against the guest view.
//
// A superseded echo names its body by the digest and size the guest's
// observation recorded, with no upload: the guest already holds what it
// wrote, and a later mutation of this Apply replaces the baseline's copy
// before the commit, so nothing ever reads it. The caller may have no
// copy left once the guest wrote again.
func (s *State) applyOne(next *workingTree[Node], ids map[string]struct{}, m execenv.ProjectionMutation, proof *observationProof, superseded bool) (step, error) {
	current, exists := next.nodes[m.Path]
	if proof != nil && (proof.digest != normalizedMutation(m) ||
		m.Operation != execenv.ProjectionCreate && current.Identity != proof.identity) {
		return step{}, execenv.ErrConflict
	}
	if m.Operation != execenv.ProjectionCreate {
		if !exists || current.EntryID != m.EntryID || current.Kind != m.Kind ||
			current.Kind == execenv.ProjectionFile && current.Version != m.ExpectedContentVersion {
			return step{}, execenv.ErrConflict
		}
	}
	delta := tree.Mutation{Path: m.Path, Kind: nodeKind(m.Kind), Expected: m.ExpectedContentVersion, Version: m.ResultingContentVersion, Overwrite: m.Overwrite}
	switch m.Operation {
	case execenv.ProjectionCreate:
		if _, duplicate := ids[m.EntryID]; exists || duplicate {
			return step{}, execenv.ErrConflict
		}
		if err := requireParent(next.nodes, m.Path); err != nil {
			return step{}, err
		}
		current = Node{EntryID: m.EntryID, Kind: m.Kind, Identity: rand.Text()}
		if proof != nil {
			current.Identity = proof.identity
		}
		ids[m.EntryID] = struct{}{}
		delta.Op = tree.OpCreate
	case execenv.ProjectionWrite:
		delta.Op = tree.OpReplace
	case execenv.ProjectionMove, execenv.ProjectionRename:
		if strings.HasPrefix(m.DestinationPath, m.Path+"/") {
			return step{}, execenv.ErrConflict
		}
		if err := requireParent(next.nodes, m.DestinationPath); err != nil {
			return step{}, err
		}
		delta.Op, delta.From, delta.Path = tree.OpMove, m.Path, m.DestinationPath
	case execenv.ProjectionDelete:
		delta.Op = tree.OpDelete
		delta.Recursive = m.Recursive != nil && *m.Recursive
		names := next.subtree(m.Path)
		if len(names) > 1 && !delta.Recursive {
			return step{}, execenv.ErrConflict
		}
		for _, name := range names {
			delete(ids, next.nodes[name].EntryID)
		}
	default:
		return step{}, execenv.ErrInvalid
	}
	if m.Content != nil {
		body := content.Blob{Digest: m.Content.Digest, Size: m.Content.Size}
		if !superseded {
			var err error
			if body, err = s.content(m.Content); err != nil {
				return step{}, err
			}
		}
		current.Content, current.Version = body, m.ResultingContentVersion
		delta.Content = body
	}
	if err := next.advance(delta, current); err != nil {
		return step{}, err
	}
	return step{mutation: delta, node: current, echo: proof != nil, cursor: m.JournalCursor}, nil
}

// superseded reports whether a later mutation of the same Apply writes
// or deletes the file the mutation at index leaves.
func superseded(mutations []execenv.ProjectionMutation, index int) bool {
	m := mutations[index]
	if m.Kind != execenv.ProjectionFile || m.Content == nil {
		return false
	}
	for _, later := range mutations[index+1:] {
		if later.EntryID == m.EntryID && (later.Operation == execenv.ProjectionWrite || later.Operation == execenv.ProjectionDelete) {
			return true
		}
	}
	return false
}

func requireParent(nodes map[string]Node, name string) error {
	parent := path.Dir(name)
	if parent == "." {
		return nil
	}
	node, ok := nodes[parent]
	if !ok || node.Kind != execenv.ProjectionDirectory {
		return execenv.ErrConflict
	}
	return nil
}
func nodeKind(kind execenv.ProjectionKind) tree.NodeKind {
	if kind == execenv.ProjectionDirectory {
		return tree.KindDirectory
	}
	return tree.KindFile
}

// GuestChanged fences projection until the guest observation has been reconciled.
// Losing that observation must never turn its bytes into an untracked overwrite.
func (s *State) GuestChanged() error {
	if s.hostCursor == execenv.MaxProjectionCursor {
		return execenv.ErrLagged
	}
	s.hostCursor++
	return nil
}

// Nodes returns a detached identity/version baseline for observation binding.
func (s *State) Nodes() map[string]Node {
	return maps.Clone(s.nodes)
}

// Holds reports whether the projection currently holds name. Held paths are
// observed even when an ignore pattern matches them.
func (s *State) Holds(name string) bool {
	_, ok := s.nodes[name]
	return ok
}
