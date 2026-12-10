package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/internal/reference"
	"github.com/go-git/go-git/v6/internal/repository"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/revlist"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/utils/ioutil"
	"github.com/go-git/go-git/v6/utils/trace"
)

// Remote operation errors and sentinel values.
var (
	NoErrAlreadyUpToDate     = errors.New("already up-to-date") //nolint:staticcheck,revive // sentinel value, not an error
	ErrDeleteRefNotSupported = errors.New("server does not support delete-refs")
	ErrForceNeeded           = errors.New("some refs were not updated")
	ErrExactSHA1NotSupported = errors.New("server does not support exact SHA1 refspec")
	ErrEmptyUrls             = errors.New("URLs cannot be empty")
	ErrRemoteRefNotFound     = errors.New("couldn't find remote ref")

	// ErrUnmatchedRefSpec is returned by Push when the source of an explicit
	// (non-wildcard) refspec is neither a local reference nor an object in the
	// local repository. The error message names the offending source. A
	// wildcard refspec that matches nothing is not an error.
	ErrUnmatchedRefSpec = errors.New("src refspec does not match any")
)

const (
	// This describes the maximum number of commits to walk when
	// computing the haves to send to a server, for each ref in the
	// repo containing this remote, when not using the multi-ack
	// protocol.  Setting this to 0 means there is no limit.
	maxHavesToVisitPerRef = 100

	// peeledSuffix is the suffix used to build peeled reference names.
	peeledSuffix = "^{}"
)

// Remote represents a connection to a remote repository.
type Remote struct {
	c *config.RemoteConfig
	s storage.Storer
}

// NewRemote creates a new Remote.
// The intended purpose is to use the Remote for tasks such as listing remote references (like using git ls-remote).
// Otherwise Remotes should be created via the use of a Repository.
func NewRemote(s storage.Storer, c *config.RemoteConfig) *Remote {
	return &Remote{s: s, c: c}
}

// Config returns the RemoteConfig object used to instantiate this Remote.
func (r *Remote) Config() *config.RemoteConfig {
	return r.c
}

func (r *Remote) String() string {
	var fetch, push string
	if len(r.c.URLs) > 0 {
		fetch = r.c.URLs[0]
		push = r.c.URLs[len(r.c.URLs)-1]
	}

	return fmt.Sprintf("%s\t%s (fetch)\n%[1]s\t%[3]s (push)", r.c.Name, fetch, push)
}

// Push performs a push to the remote. Returns NoErrAlreadyUpToDate if the
// remote was already up-to-date.
// Malformed wildcard source patterns are rejected before contacting the remote.
// Returns ErrUnmatchedRefSpec if the source of an explicit refspec is neither a
// local reference nor a local object; a wildcard refspec matching nothing is
// not an error.
func (r *Remote) Push(o *PushOptions) error {
	return r.PushContext(context.Background(), o)
}

// PushContext performs a push to the remote. Returns NoErrAlreadyUpToDate if
// the remote was already up-to-date.
// Malformed wildcard source patterns are rejected before contacting the remote.
// Returns ErrUnmatchedRefSpec if the source of an explicit refspec is neither a
// local reference nor a local object; a wildcard refspec matching nothing is
// not an error.
//
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects the
// transport operations.
func (r *Remote) PushContext(ctx context.Context, o *PushOptions) (err error) {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: git command: git push", time.Since(start).Seconds())
		}()
	}

	if err := o.Validate(); err != nil {
		return err
	}

	for _, spec := range o.RefSpecs {
		if !spec.IsWildcard() {
			continue
		}
		// A source glob must satisfy Git's refname rules with one wildcard
		// and one-level names allowed. A fixed invalid prefix or suffix must
		// fail before pruning can mistake filtered sources for missing refs.
		// See https://github.com/git/git/blob/1630431f326e15fcde608827b5ff38422528eb59/refspec.c#L119-L134.
		name := strings.ReplaceAll(spec.Src(), "*", "x")
		if !strings.Contains(name, "/") {
			name = plumbing.RefPrefix + name
		}
		if err := plumbing.ReferenceName(name).Validate(); err != nil {
			return fmt.Errorf("%w: invalid source pattern %q", plumbing.ErrInvalidReferenceName, spec.Src())
		}
	}

	if o.RemoteName != r.c.Name {
		return fmt.Errorf("remote names don't match: %s != %s", o.RemoteName, r.c.Name)
	}

	if o.RemoteURL == "" && len(r.c.URLs) > 0 {
		o.RemoteURL = r.c.URLs[len(r.c.URLs)-1]
	}

	cl, req, err := newClient(o.RemoteURL, o.ClientOptions)
	if err != nil {
		return err
	}

	req.Command = transport.ReceivePackService
	sess, err := cl.Handshake(ctx, req)
	if err != nil {
		return err
	}
	defer ioutil.CheckClose(sess, &err)

	rRefs, err := sess.GetRemoteRefs(ctx, nil)
	if err != nil {
		return err
	}

	remoteRefs := referenceStorageFromRefs(rRefs.References, true)
	if err := r.checkRequireRemoteRefs(o.RequireRemoteRefs, remoteRefs); err != nil {
		return err
	}

	return r.sendPack(ctx, sess, remoteRefs, o)
}

func (r *Remote) sendPack(ctx context.Context, sess transport.Session, remoteRefs storer.ReferenceStorer, o *PushOptions) error {
	isDelete := false
	allDelete := true
	for _, rs := range o.RefSpecs {
		if rs.IsDelete() {
			isDelete = true
		} else {
			allDelete = false
		}
		if isDelete && !allDelete {
			break
		}
	}

	// TODO: support delete-refs
	caps := sess.Capabilities() // server capabilities
	if isDelete && !caps.Supports(capability.DeleteRefs) {
		return ErrDeleteRefNotSupported
	}

	if o.Force {
		for i := 0; i < len(o.RefSpecs); i++ {
			rs := &o.RefSpecs[i]
			if !rs.IsForceUpdate() && !rs.IsDelete() {
				o.RefSpecs[i] = config.RefSpec("+" + rs.String())
			}
		}
	}

	localRefs, err := reference.References(r.s)
	if err != nil {
		return err
	}
	// Storage enumeration is also used by repository maintenance and must
	// remain complete. Only push candidates exclude malformed ordinary refs,
	// including stale lock files that Git's files ref iterator skips.
	pushRefs := localRefs[:0]
	for _, ref := range localRefs {
		if ref.Name().IsUnderRefs() {
			if err := ref.Name().Validate(); err != nil {
				// An explicit source must fail rather than disappear: prune
				// would interpret its absence as a request to delete its
				// mapped destination. Wildcards still skip malformed entries.
				for _, spec := range o.RefSpecs {
					if !spec.IsWildcard() && spec.Match(ref.Name()) {
						return err
					}
				}
				continue
			}
		}
		pushRefs = append(pushRefs, ref)
	}
	localRefs = pushRefs

	cmds := make([]*packp.Command, 0)
	if err := r.addReferencesToUpdate(o.RefSpecs, localRefs, remoteRefs, &cmds, o.Prune, o.ForceWithLease); err != nil {
		return err
	}

	if o.FollowTags {
		if err := r.addReachableTags(localRefs, remoteRefs, &cmds); err != nil {
			return err
		}
	}
	// Refspecs can turn a valid source into an invalid destination. Validate
	// the complete command list before any update is sent to the remote.
	for _, cmd := range cmds {
		if err := cmd.Name.Validate(); err != nil {
			return err
		}
	}

	if len(cmds) == 0 {
		return NoErrAlreadyUpToDate
	}

	objects := objectsToPush(cmds)
	haves, err := referencesToHashes(remoteRefs)
	if err != nil {
		return err
	}

	stop, err := r.s.Shallow()
	if err != nil {
		return err
	}

	// if we have shallow we should include this as part of the objects that
	// we are aware.
	haves = append(haves, stop...)

	var hashesToPush []plumbing.Hash
	// Avoid the expensive revlist operation if we're only doing deletes.
	if !allDelete {
		hashesToPush, err = revlist.Objects(r.s, objects, haves)
		if err != nil {
			return err
		}
	}

	if len(hashesToPush) == 0 {
		allDelete = true
		for _, command := range cmds {
			if command.Action() != packp.Delete {
				allDelete = false
				break
			}
		}
	}

	if err := pushHashes(ctx, sess, r.s, cmds, hashesToPush, allDelete, o); err != nil {
		return err
	}

	return r.updateRemoteReferenceStorage(cmds)
}

func (r *Remote) useRefDeltas(ar *packp.AdvRefs) bool {
	return !ar.Capabilities.Supports(capability.OFSDelta)
}

func (r *Remote) addReachableTags(localRefs []*plumbing.Reference, remoteRefs storer.ReferenceStorer, cmds *[]*packp.Command) error {
	tags := make(map[plumbing.Reference]struct{})
	// get a list of all tags locally
	for _, ref := range localRefs {
		if strings.HasPrefix(string(ref.Name()), "refs/tags") {
			tags[*ref] = struct{}{}
		}
	}

	remoteRefIter, err := remoteRefs.IterReferences()
	if err != nil {
		return err
	}

	// remove any that are already on the remote
	if err := remoteRefIter.ForEach(func(reference *plumbing.Reference) error {
		delete(tags, *reference)
		return nil
	}); err != nil {
		return err
	}

	for tag := range tags {
		tagObject, err := object.GetObject(r.s, tag.Hash())
		var tagCommit *object.Commit
		if err != nil {
			return fmt.Errorf("get tag object: %w", err)
		}

		if tagObject.Type() != plumbing.TagObject {
			continue
		}

		annotatedTag, ok := tagObject.(*object.Tag)
		if !ok {
			return errors.New("could not get annotated tag object")
		}

		tagCommit, err = object.GetCommit(r.s, annotatedTag.Target)
		if err != nil {
			return fmt.Errorf("get annotated tag commit: %w", err)
		}

		// only include tags that are reachable from one of the refs
		// already being pushed
		for _, cmd := range *cmds {
			if tag.Name() == cmd.Name {
				continue
			}

			if strings.HasPrefix(cmd.Name.String(), "refs/tags") {
				continue
			}

			c, err := object.GetCommit(r.s, cmd.New)
			if err != nil {
				return fmt.Errorf("get commit %v: %w", cmd.Name, err)
			}

			if isAncestor, err := tagCommit.IsAncestor(c); err == nil && isAncestor {
				*cmds = append(*cmds, &packp.Command{
					Name: tag.Name(),
					Old:  plumbing.ZeroID(tag.Hash().Format()),
					New:  tag.Hash(),
				})
			}
		}
	}

	return nil
}

func (r *Remote) updateRemoteReferenceStorage(
	cmds []*packp.Command,
) error {
	for _, spec := range r.c.Fetch {
		for _, c := range cmds {
			if !spec.Match(c.Name) {
				continue
			}

			local := spec.Dst(c.Name)
			ref := plumbing.NewHashReference(local, c.New)
			switch c.Action() {
			case packp.Create, packp.Update:
				if err := r.s.SetReference(ref); err != nil {
					return err
				}
			case packp.Delete:
				if err := r.s.RemoveReference(local); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// FetchContext fetches references along with the objects necessary to complete
// their histories.
//
// Returns nil if the operation is successful, NoErrAlreadyUpToDate if there are
// no changes to be fetched, or an error.
//
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects the
// transport operations.
func (r *Remote) FetchContext(ctx context.Context, o *FetchOptions) error {
	_, err := r.fetch(ctx, o)
	return err
}

// fetchRefPrefixes derives the ls-refs "ref-prefix" hints for a fetch from its
// refspecs and tag mode, mirroring canonical git (builtin/fetch.c,
// builtin/clone.c). HEAD is always included so default-branch resolution keeps
// working (e.g. on clone), and refs/tags/ is added when tags are being
// followed.
//
// ref-prefix is purely an optimization, so the returned prefixes must cover
// every ref the fetch could match. When a refspec cannot be safely turned into
// a prefix (an exact-OID source) or there are no refspecs, it returns nil to
// request the full advertisement rather than risk under-scoping it.
func fetchRefPrefixes(specs []config.RefSpec, tags plumbing.TagMode) []string {
	if len(specs) == 0 {
		return nil
	}

	prefixes := make([]string, 0, len(specs)+2)
	for _, rs := range specs {
		if rs.IsExactSHA1() {
			return nil
		}
		src := rs.Src()
		if src == "" {
			return nil
		}
		if prefix, _, found := strings.Cut(src, "*"); found {
			// A wildcard: the prefix is the literal part before '*'. A leading
			// wildcard trims to an empty prefix, which would emit an invalid
			// "ref-prefix " argument, so request the full advertisement instead
			// of under-scoping it.
			if prefix == "" {
				return nil
			}
			prefixes = append(prefixes, prefix)
			continue
		}

		// A HEAD source (single-branch clone, "+HEAD:...") resolves through a
		// symref to a branch under refs/heads/. HEAD itself is appended
		// unconditionally below, so advertise that namespace too; otherwise a
		// v2 server that strictly honours ref-prefix omits the resolved branch
		// and it cannot be fetched. Matches git clone.
		if src == "HEAD" {
			prefixes = append(prefixes, plumbing.RefHeadPrefix)
			continue
		}

		// A non-wildcard source may be a short name (e.g. "master"). A v2 server
		// prefix-matches ref-prefix against the full refname, so "master" alone
		// would never match refs/heads/master. Expand it to every candidate
		// full name, mirroring canonical git's refspec_ref_prefixes ->
		// expand_ref_prefix (refspec.c, refs.c).
		for _, rule := range plumbing.RefRevParseRules {
			prefixes = append(prefixes, fmt.Sprintf(rule, src))
		}
	}

	// Order matches canonical git: refspec prefixes, then refs/tags/, then
	// HEAD last (builtin/clone.c, builtin/fetch.c).
	if tags == plumbing.AllTags || tags == plumbing.TagFollowing {
		prefixes = append(prefixes, "refs/tags/")
	}
	prefixes = append(prefixes, "HEAD")
	return prefixes
}

// Fetch fetches references along with the objects necessary to complete their
// histories.
//
// Returns nil if the operation is successful, NoErrAlreadyUpToDate if there are
// no changes to be fetched, or an error.
func (r *Remote) Fetch(o *FetchOptions) error {
	return r.FetchContext(context.Background(), o)
}

func (r *Remote) fetch(ctx context.Context, o *FetchOptions) (sto storer.ReferenceStorer, err error) {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: git command: git fetch", time.Since(start).Seconds())
		}()
	}

	if r.c == nil {
		return nil, errors.New("cannot fetch: RemoteConfig is nil")
	}

	if o.RemoteName == "" {
		o.RemoteName = r.c.Name
	}

	if err = o.Validate(); err != nil {
		return nil, err
	}

	// Fail before opening a connection rather than after the objects have
	// landed. A filtered fetch stored as an ordinary pack leaves a repository
	// git reports as corrupt and refuses to gc, so if this storage cannot record
	// the pack as coming from a promisor remote, the fetch does not start.
	if o.Filter != "" && !packfile.SupportsPromisorPacks(r.s) {
		return nil, fmt.Errorf("%w: refusing to fetch with filter %q",
			packfile.ErrPromisorPacksUnsupported, o.Filter)
	}

	if len(o.RefSpecs) == 0 {
		o.RefSpecs = r.c.Fetch
	}

	if o.RemoteURL == "" {
		o.RemoteURL = r.c.URLs[0]
	}

	cl, req, err := newClient(o.RemoteURL, o.ClientOptions)
	if err != nil {
		return nil, err
	}

	req.Command = transport.UploadPackService
	req.Protocol = r.transportProtocol()
	sess, err := cl.Handshake(ctx, req)
	if err != nil {
		return nil, err
	}
	defer ioutil.CheckClose(sess, &err)

	if err := r.isSupportedRefSpec(o.RefSpecs, sess.Capabilities()); err != nil {
		return nil, err
	}

	rRefs, err := sess.GetRemoteRefs(ctx, &transport.GetRemoteRefsOptions{
		RefPrefixes: fetchRefPrefixes(o.RefSpecs, o.Tags),
	})
	if err != nil {
		return nil, err
	}

	remoteRefs := referenceStorageFromRefs(rRefs.References, true)
	localRefs, err := reference.References(r.s)
	if err != nil {
		return nil, err
	}
	refs, specToRefs, err := calculateRefs(o.RefSpecs, remoteRefs, o.Tags)
	if err != nil {
		return nil, err
	}

	var shallows []plumbing.Hash
	if o.Depth != 0 {
		shallows, err = r.s.Shallow()
		if err != nil {
			return nil, err
		}
	}

	var haves []plumbing.Hash
	wants, _ := getWants(r.s, refs, o.Depth)
	if o.Tags == plumbing.TagFollowing {
		tagWants, err := r.followedTagWants(remoteRefs, rRefs.References, localRefs, wants)
		if err != nil {
			return nil, err
		}
		wants = append(wants, tagWants...)
	}
	if len(wants) > 0 {
		haves, err = getHaves(localRefs, remoteRefs, r.s, o.Depth)
		if err != nil {
			return nil, err
		}

		// When performing a shallow fetch, exclude any shallow-boundary commits
		// from the haves list. Shallow commits are already communicated to the
		// server via the "shallow" packets in the upload-request. Including them
		// in HAVE would lead the server to treat their ancestors as present on
		// the client (because HAVE X implies the client has X and all its
		// ancestors), which contradicts the shallow boundary and causes the
		// server to send an empty packfile even when the client is missing
		// objects that are ancestors of its shallow commits.
		if len(shallows) > 0 {
			shallowSet := make(map[plumbing.Hash]bool, len(shallows))
			for _, h := range shallows {
				shallowSet[h] = true
			}
			filtered := haves[:0]
			for _, h := range haves {
				if !shallowSet[h] {
					filtered = append(filtered, h)
				}
			}
			haves = filtered
		}

		req := &transport.FetchRequest{
			Wants:       wants,
			Haves:       haves,
			Depth:       o.Depth,
			Progress:    o.Progress,
			IncludeTags: o.Tags == plumbing.TagFollowing,
			Filter:      o.Filter,
		}

		if err := sess.Fetch(ctx, r.s, req); err != nil && !errors.Is(err, transport.ErrNoChange) {
			// Note: We receive ErrNoChange when remote is the same as local. At
			// this point, we have everything we're asking for.
			return nil, err
		}

		if o.Filter != "" {
			if err := r.recordPromisor(o.Filter); err != nil {
				return nil, err
			}
		}
	}

	if len(wants) > 0 && o.Tags == plumbing.TagFollowing {
		if err := r.backfillTags(ctx, cl, req, sess, rRefs.References, remoteRefs, localRefs, refs); err != nil {
			return nil, err
		}
	}

	var updatedPrune bool
	if o.Prune {
		updatedPrune, err = r.pruneRemotes(o.RefSpecs, localRefs, remoteRefs)
		if err != nil {
			return nil, err
		}
	}

	updated, err := r.updateLocalReferenceStorage(o.RefSpecs, refs, remoteRefs, specToRefs, o.Tags, o.Force)
	if err != nil {
		return nil, err
	}

	if !updated {
		updated, err = depthChanged(shallows, r.s)
		if err != nil {
			return nil, fmt.Errorf("error checking depth change: %v", err)
		}
	}

	if !updated && !updatedPrune {
		// No references updated, but may have fetched new objects, check if we now have any of our wants
		for _, hash := range wants {
			exists, _ := objectExists(r.s, hash)
			if exists {
				updated = true
				break
			}
		}

		if !updated {
			return remoteRefs, NoErrAlreadyUpToDate
		}
	}

	return remoteRefs, nil
}

func referenceStorageFromRefs(refs []*plumbing.Reference, filterPeeled bool) memory.ReferenceStorage {
	refStore := memory.ReferenceStorage{}
	for _, ref := range refs {
		if filterPeeled && strings.HasSuffix(ref.Name().String(), peeledSuffix) {
			continue
		}
		if !usableRemoteRef(ref.Name()) {
			trace.General.Printf("ignoring ref with broken name %q", ref.Name().String())
			continue
		}
		_ = refStore.SetReference(ref)
	}
	return refStore
}

// unstorableRefName reports whether err says the storer refused name for what
// the name is, rather than for anything about the fetch.
//
// A refspec builds a destination name the remote did not choose, so a name the
// storer will not take can arrive even after the advertisement has been
// filtered — "+refs/*:refs/*" onto a remote name go-git holds to a stricter
// rule than check_refname_format, say. Git answers per-reference rather than
// per-fetch: get_fetch_map (remote.c) reports the name it is ignoring, and the
// fetch finishes with the references that remain, exiting 0.
//
// Every arm of the storer's name gate wraps plumbing.ErrInvalidReferenceName,
// so this recognises all of them rather than the format rule alone. That
// matters because go-git refuses a wider set than Git does — the components an
// HFS+ or NTFS filesystem folds to a dot — and those names reach here having
// passed the advertisement filter, which is a faithful check_refname_format.
//
// https://github.com/git/git/blob/1630431f326e15fcde608827b5ff38422528eb59/remote.c#L2165-L2176
func unstorableRefName(name, source plumbing.ReferenceName, err error) bool {
	if !errors.Is(err, plumbing.ErrInvalidReferenceName) {
		return false
	}

	trace.General.Printf("ignoring local ref %q from remote ref %q: %q", name.String(), source.String(), err.Error())
	return true
}

// usableRemoteRef reports whether an advertised reference name is one this
// side can do anything with.
//
// A remote is free to advertise a name go-git will not store, and one that
// serves a repository holding a stale lock file or a name some other tool left
// behind will do exactly that. Dropping it here, where the advertisement first
// becomes a list, keeps it out of refspec matching, out of the want list and
// out of the storer, so a single unusable name costs that one reference rather
// than the whole fetch.
//
// This is what Git does in filter_refs (fetch-pack.c): an advertised name under
// refs/ that fails the format check is dropped without a message, before it
// can be matched against anything.
//
// Only names under refs/ are judged, as there: HEAD is advertised and is not
// one. Git also relies on this to drop the null-object-id entries it emits for
// a broken name, which go-git would otherwise ask the remote to send.
//
// https://github.com/git/git/blob/1630431f326e15fcde608827b5ff38422528eb59/fetch-pack.c#L711-L718
func usableRemoteRef(name plumbing.ReferenceName) bool {
	if !name.IsUnderRefs() {
		return true
	}

	return name.Validate() == nil
}

func depthChanged(before []plumbing.Hash, s storage.Storer) (bool, error) {
	after, err := s.Shallow()
	if err != nil {
		return false, err
	}

	if len(before) != len(after) {
		return true, nil
	}

	bm := make(map[plumbing.Hash]bool, len(before))
	for _, b := range before {
		bm[b] = true
	}
	for _, a := range after {
		if _, ok := bm[a]; !ok {
			return true, nil
		}
	}

	return false, nil
}

func newClient(rawURL string, opts []client.Option) (*client.Client, *transport.Request, error) {
	u, err := transport.ParseURL(rawURL)
	if err != nil {
		return nil, nil, err
	}

	cl := client.New(opts...)
	return cl, &transport.Request{URL: u}, nil
}

// transportProtocol returns the wire protocol version configured for this
// remote's repository (the protocol.version setting), defaulting to
// config.DefaultProtocolVersion. It is used for ref discovery and fetch;
// push always uses v0/v1, since protocol v2 has no push.
func (r *Remote) transportProtocol() protocol.Version {
	if r.s == nil {
		return config.DefaultProtocolVersion
	}
	cfg, err := r.s.Config()
	if err != nil || cfg == nil {
		return config.DefaultProtocolVersion
	}
	return cfg.Protocol.Version
}

// recordPromisor marks this remote as a promisor remote and stores the filter
// that was used, mirroring what git records for a partial clone.
//
// Both keys matter. promisor is what lets git accept that the filtered-out
// objects are absent on purpose, and partialclonefilter is what makes git
// reapply the same filter on later fetches. Recording the first without the
// second leaves the repository fetching unfiltered while missing objects, which
// fails in index-pack resolving deltas against bases it never receives.
//
// The filter is recorded once and then left alone, which is git's behaviour: it
// is the default reapplied to later fetches, not a record of the most recent
// one.
//
// Nothing is recorded for a fetch that did not come from a configured remote:
// an anonymous URL fetch has no remote section to write to, and git leaves the
// configured remotes alone in that case too.
func (r *Remote) recordPromisor(filter packp.Filter) error {
	if r.s == nil || r.c == nil || r.c.Name == "" {
		return nil
	}

	cfg, err := r.s.Config()
	if err != nil {
		return err
	}

	remote, ok := cfg.Remotes[r.c.Name]
	if !ok {
		return nil
	}

	// A filter already recorded for this remote is left alone, even when this
	// fetch used a different one. Git treats the first filter as the default to
	// reapply to later fetches and does not rewrite it
	// (list-objects-filter-options.c partial_clone_register returns early once
	// the remote has a partialclonefilter), so overwriting it here would change
	// what an unfiltered `git fetch` does afterwards.
	if remote.Promisor && remote.PartialCloneFilter != "" {
		return nil
	}

	if !remote.Promisor {
		remote.Promisor = true

		// Partial clone is a repository format extension, so the format
		// version has to allow extensions to be present at all. Git raises it
		// when first registering the remote, for the same reason.
		cfg.Core.RepositoryFormatVersion = formatcfg.Version1
	}

	remote.PartialCloneFilter = string(filter)

	if err := r.s.SetConfig(cfg); err != nil {
		return err
	}

	// Keep the in-memory view consistent with what was just stored, so a
	// caller holding this Remote sees the recorded filter.
	r.c.Promisor = remote.Promisor
	r.c.PartialCloneFilter = remote.PartialCloneFilter

	return nil
}

func (r *Remote) pruneRemotes(specs []config.RefSpec, localRefs []*plumbing.Reference, remoteRefs storer.ReferenceStorer) (bool, error) {
	var updatedPrune bool
	for _, spec := range specs {
		rev := spec.Reverse()
		for _, ref := range localRefs {
			if !rev.Match(ref.Name()) {
				continue
			}
			_, err := remoteRefs.Reference(rev.Dst(ref.Name()))
			if errors.Is(err, plumbing.ErrReferenceNotFound) {
				updatedPrune = true
				err := r.s.RemoveReference(ref.Name())
				if err != nil {
					return false, err
				}
			}
		}
	}
	return updatedPrune, nil
}

func (r *Remote) addReferencesToUpdate(
	refspecs []config.RefSpec,
	localRefs []*plumbing.Reference,
	remoteRefs storer.ReferenceStorer,
	cmds *[]*packp.Command,
	prune bool,
	forceWithLease *ForceWithLease,
) error {
	// This references dictionary will be used to search references by name.
	refsDict := make(map[string]*plumbing.Reference)
	for _, ref := range localRefs {
		refsDict[ref.Name().String()] = ref
	}

	for _, rs := range refspecs {
		if rs.IsDelete() {
			if err := r.deleteReferences(rs, remoteRefs, refsDict, cmds, false); err != nil {
				return err
			}
		} else {
			err := r.addOrUpdateReferences(rs, localRefs, refsDict, remoteRefs, cmds, forceWithLease)
			if err != nil {
				return err
			}

			if prune {
				if err := r.deleteReferences(rs, remoteRefs, refsDict, cmds, true); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func (r *Remote) addOrUpdateReferences(
	rs config.RefSpec,
	localRefs []*plumbing.Reference,
	refsDict map[string]*plumbing.Reference,
	remoteRefs storer.ReferenceStorer,
	cmds *[]*packp.Command,
	forceWithLease *ForceWithLease,
) error {
	// If it is not a wildcard refspec we can directly search for the reference
	// in the references dictionary.
	if !rs.IsWildcard() {
		ref, ok := refsDict[rs.Src()]
		if !ok {
			object, err := object.GetObject(r.s, plumbing.NewHash(rs.Src()))
			switch {
			case err == nil:
				return r.addObject(rs, remoteRefs, object.ID(), cmds)
			case errors.Is(err, plumbing.ErrObjectNotFound):
				return fmt.Errorf("%w: %q", ErrUnmatchedRefSpec, rs.Src())
			}
			return err
		}

		return r.addReferenceIfRefSpecMatches(rs, remoteRefs, ref, cmds, forceWithLease)
	}

	for _, ref := range localRefs {
		err := r.addReferenceIfRefSpecMatches(rs, remoteRefs, ref, cmds, forceWithLease)
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *Remote) deleteReferences(rs config.RefSpec,
	remoteRefs storer.ReferenceStorer,
	refsDict map[string]*plumbing.Reference,
	cmds *[]*packp.Command,
	prune bool,
) error {
	iter, err := remoteRefs.IterReferences()
	if err != nil {
		return err
	}

	return iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() != plumbing.HashReference {
			return nil
		}

		if prune {
			rs := rs.Reverse()
			if !rs.Match(ref.Name()) {
				return nil
			}

			if _, ok := refsDict[rs.Dst(ref.Name()).String()]; ok {
				return nil
			}
		} else if rs.Dst("") != ref.Name() {
			return nil
		}

		cmd := &packp.Command{
			Name: ref.Name(),
			Old:  ref.Hash(),
			New:  plumbing.ZeroID(ref.Hash().Format()),
		}
		*cmds = append(*cmds, cmd)
		return nil
	})
}

func (r *Remote) addObject(rs config.RefSpec,
	remoteRefs storer.ReferenceStorer, localObject plumbing.Hash,
	cmds *[]*packp.Command,
) error {
	if rs.IsWildcard() {
		return errors.New("can't use wildcard together with hash refspecs")
	}

	cmd := &packp.Command{
		Name: rs.Dst(""),
		Old:  plumbing.ZeroID(localObject.Format()),
		New:  localObject,
	}
	remoteRef, err := remoteRefs.Reference(cmd.Name)
	if err == nil {
		if remoteRef.Type() != plumbing.HashReference {
			// TODO: check actual git behavior here
			return nil
		}

		cmd.Old = remoteRef.Hash()
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return err
	}
	if cmd.Old == cmd.New {
		return nil
	}
	if !rs.IsForceUpdate() {
		if err := checkTagUpdate(cmd); err != nil {
			return err
		}
		if err := checkFastForwardUpdate(r.s, remoteRefs, cmd); err != nil {
			return err
		}
	}

	*cmds = append(*cmds, cmd)
	return nil
}

func (r *Remote) addReferenceIfRefSpecMatches(rs config.RefSpec,
	remoteRefs storer.ReferenceStorer, localRef *plumbing.Reference,
	cmds *[]*packp.Command, forceWithLease *ForceWithLease,
) error {
	if localRef.Type() != plumbing.HashReference {
		return nil
	}

	if !rs.Match(localRef.Name()) {
		return nil
	}

	cmd := &packp.Command{
		Name: rs.Dst(localRef.Name()),
		Old:  plumbing.ZeroID(localRef.Hash().Format()),
		New:  localRef.Hash(),
	}

	remoteRef, err := remoteRefs.Reference(cmd.Name)
	if err == nil {
		if remoteRef.Type() != plumbing.HashReference {
			// TODO: check actual git behavior here
			return nil
		}

		cmd.Old = remoteRef.Hash()
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return err
	}

	if cmd.Old == cmd.New {
		return nil
	}

	if forceWithLease != nil {
		if err = r.checkForceWithLease(localRef, cmd, forceWithLease); err != nil {
			return err
		}
	} else if !rs.IsForceUpdate() {
		if err := checkTagUpdate(cmd); err != nil {
			return err
		}
		if err := checkFastForwardUpdate(r.s, remoteRefs, cmd); err != nil {
			return err
		}
	}

	*cmds = append(*cmds, cmd)
	return nil
}

func (r *Remote) checkForceWithLease(localRef *plumbing.Reference, cmd *packp.Command, forceWithLease *ForceWithLease) error {
	remotePrefix := fmt.Sprintf("refs/remotes/%s/", r.Config().Name)

	ref, err := storer.ResolveReference(
		r.s,
		plumbing.ReferenceName(remotePrefix+strings.ReplaceAll(localRef.Name().String(), plumbing.RefHeadPrefix, "")),
	)
	if err != nil {
		return err
	}

	if forceWithLease.RefName.String() == "" || (forceWithLease.RefName == cmd.Name) {
		expectedOID := ref.Hash()

		if !forceWithLease.Hash.IsZero() {
			expectedOID = forceWithLease.Hash
		}

		if cmd.Old != expectedOID {
			return fmt.Errorf("non-fast-forward update: %s", cmd.Name.String())
		}
	}

	return nil
}

func checkTagUpdate(cmd *packp.Command) error {
	if cmd.Name.IsTag() && !cmd.Old.IsZero() {
		return fmt.Errorf("tag already exists: %s", cmd.Name.String())
	}

	return nil
}

func getRemoteRefsFromStorer(remoteRefStorer storer.ReferenceStorer) (
	map[plumbing.Hash]bool, error,
) {
	remoteRefs := map[plumbing.Hash]bool{}
	iter, err := remoteRefStorer.IterReferences()
	if err != nil {
		return nil, err
	}
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() != plumbing.HashReference {
			return nil
		}
		remoteRefs[ref.Hash()] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	return remoteRefs, nil
}

// getHavesFromRef populates the given `haves` map with the given
// reference, and up to `maxHavesToVisitPerRef` ancestor commits.
func getHavesFromRef(
	ref *plumbing.Reference,
	remoteRefs map[plumbing.Hash]bool,
	s storage.Storer,
	haves map[plumbing.Hash]bool,
	depth int,
) error {
	h := ref.Hash()
	if haves[h] {
		return nil
	}

	commit, err := object.GetCommit(s, h)
	if err != nil {
		if !errors.Is(err, plumbing.ErrObjectNotFound) {
			// Ignore the error if this isn't a commit.
			haves[ref.Hash()] = true
		}
		return nil
	}

	// Until go-git supports proper commit negotiation during an
	// upload pack request, include up to `maxHavesToVisitPerRef`
	// commits from the history of each ref.
	walker := object.NewCommitPreorderIter(commit, haves, nil)
	toVisit := maxHavesToVisitPerRef
	// But only need up to the requested depth
	if depth > 0 && depth < maxHavesToVisitPerRef {
		toVisit = depth
	}
	// It is safe to ignore any error here as we are just trying to find the references that we already have
	// An example of a legitimate failure is we have a shallow clone and don't have the previous commit(s)
	_ = walker.ForEach(func(c *object.Commit) error {
		haves[c.Hash] = true
		toVisit--
		// If toVisit starts out at 0 (indicating there is no
		// max), then it will be negative here and we won't stop
		// early.
		if toVisit == 0 || remoteRefs[c.Hash] {
			return storer.ErrStop
		}
		return nil
	})

	return nil
}

func getHaves(
	localRefs []*plumbing.Reference,
	remoteRefStorer storer.ReferenceStorer,
	s storage.Storer,
	depth int,
) ([]plumbing.Hash, error) {
	haves := map[plumbing.Hash]bool{}

	// Build a map of all the remote references, to avoid loading too
	// many parent commits for references we know don't need to be
	// transferred.
	remoteRefs, err := getRemoteRefsFromStorer(remoteRefStorer)
	if err != nil {
		return nil, err
	}

	for _, ref := range localRefs {
		if haves[ref.Hash()] {
			continue
		}

		if ref.Type() != plumbing.HashReference {
			continue
		}

		err = getHavesFromRef(ref, remoteRefs, s, haves, depth)
		if err != nil {
			return nil, err
		}
	}

	result := make([]plumbing.Hash, 0, len(haves))
	for h := range haves {
		result = append(result, h)
	}

	return result, nil
}

const refspecAllTags = "refs/tags/*:refs/tags/*"

func calculateRefs(
	spec []config.RefSpec,
	remoteRefs storer.ReferenceStorer,
	tagMode plumbing.TagMode,
) (memory.ReferenceStorage, [][]*plumbing.Reference, error) {
	if tagMode == plumbing.AllTags {
		spec = append(spec, refspecAllTags)
	}

	refs := make(memory.ReferenceStorage)
	// list of references matched for each spec
	specToRefs := make([][]*plumbing.Reference, len(spec))
	for i := range spec {
		var err error
		specToRefs[i], err = doCalculateRefs(spec[i], remoteRefs, refs)
		if err != nil {
			return nil, nil, err
		}
	}

	return refs, specToRefs, nil
}

func doCalculateRefs(
	s config.RefSpec,
	remoteRefs storer.ReferenceStorer,
	refs memory.ReferenceStorage,
) ([]*plumbing.Reference, error) {
	var refList []*plumbing.Reference

	if s.IsExactSHA1() {
		ref := plumbing.NewHashReference(s.Dst(""), plumbing.NewHash(s.Src()))

		refList = append(refList, ref)
		return refList, refs.SetReference(ref)
	}

	var matched bool
	onMatched := func(ref *plumbing.Reference) error {
		if ref.Type() == plumbing.SymbolicReference {
			target, err := storer.ResolveReference(remoteRefs, ref.Name())
			if err != nil {
				return err
			}

			ref = plumbing.NewHashReference(ref.Name(), target.Hash())
		}

		if ref.Type() != plumbing.HashReference {
			return nil
		}

		matched = true
		refList = append(refList, ref)
		return refs.SetReference(ref)
	}

	var ret error
	if s.IsWildcard() {
		iter, err := remoteRefs.IterReferences()
		if err != nil {
			return nil, err
		}
		ret = iter.ForEach(func(ref *plumbing.Reference) error {
			if !s.Match(ref.Name()) {
				return nil
			}

			return onMatched(ref)
		})
	} else {
		var resolvedRef *plumbing.Reference
		src := s.Src()
		resolvedRef, ret = repository.ExpandRef(remoteRefs, plumbing.ReferenceName(src))
		if ret == nil {
			ret = onMatched(resolvedRef)
		}
	}

	if !matched && !s.IsWildcard() {
		return nil, fmt.Errorf("%w: %s", ErrRemoteRefNotFound, s.Src())
	}

	return refList, ret
}

func getWants(localStorer storage.Storer, refs memory.ReferenceStorage, depth int) ([]plumbing.Hash, error) {
	// If depth is anything other than 1 and the repo has shallow commits then just because we have the commit
	// at the reference doesn't mean that we don't still need to fetch the parents
	shallow := false
	if depth != 1 {
		if s, _ := localStorer.Shallow(); len(s) > 0 {
			shallow = true
		}
	}

	wants := map[plumbing.Hash]bool{}
	for _, ref := range refs {
		hash := ref.Hash()
		exists, err := objectExists(localStorer, ref.Hash())
		if err != nil {
			return nil, err
		}

		if !exists || shallow {
			wants[hash] = true
		}
	}

	result := make([]plumbing.Hash, 0, len(wants))
	for h := range wants {
		result = append(result, h)
	}

	return result, nil
}

func objectExists(s storer.EncodedObjectStorer, h plumbing.Hash) (bool, error) {
	_, err := s.EncodedObject(plumbing.AnyObject, h)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return false, nil
	}

	return true, err
}

func checkFastForwardUpdate(s storer.EncodedObjectStorer, remoteRefs storer.ReferenceStorer, cmd *packp.Command) error {
	if cmd.Old.IsZero() {
		_, err := remoteRefs.Reference(cmd.Name)
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			return nil
		}

		if err != nil {
			return err
		}

		return fmt.Errorf("non-fast-forward update: %s", cmd.Name.String())
	}

	var shallows []plumbing.Hash
	if ss, ok := s.(storer.ShallowStorer); ok {
		shallows, _ = ss.Shallow()
	}

	ff, err := isFastForward(s, cmd.Old, cmd.New, shallows)
	if err != nil {
		return err
	}

	if !ff {
		return fmt.Errorf("non-fast-forward update: %s", cmd.Name.String())
	}

	return nil
}

// isFastForward reports whether newHash is a descendant of old in the commit
// graph stored in s. shallows is the list of commits that act as boundary
// nodes for a shallow clone; commits reachable only through those boundaries
// are not locally available.
//
// When shallows are present and the ancestry of newHash cannot be fully
// traced back to old using only local commits, we conservatively return
// true (assume fast-forward) to avoid a false negative caused by the
// shallow boundary. This mirrors git(1)'s behavior for shallow fetches:
// ancestry checks are relaxed once history is truncated, at the cost of
// not being able to prove fast-forward strictly from local data.
func isFastForward(s storer.EncodedObjectStorer, old, newHash plumbing.Hash, shallows []plumbing.Hash) (bool, error) {
	c, err := object.GetCommit(s, newHash)
	if err != nil {
		return false, err
	}

	// Build a set of shallow commits so we can detect when the walk actually
	// reaches a shallow boundary (as opposed to merely knowing shallows exist).
	shallowsSet := make(map[plumbing.Hash]struct{}, len(shallows))
	for _, sh := range shallows {
		shallowsSet[sh] = struct{}{}
	}

	// For each known shallow commit, mark its parent hashes as boundaries so
	// the walker never tries to load commits that are not stored locally.
	parentsToIgnore := make([]plumbing.Hash, 0, len(shallows))
	for _, sh := range shallows {
		shallowCommit, err := object.GetCommit(s, sh)
		if err != nil {
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				// Shallow marker may reference a commit we no longer have; skip.
				continue
			}
			return false, err
		}
		parentsToIgnore = append(parentsToIgnore, shallowCommit.ParentHashes...)
	}

	found := false
	boundedByShallow := false
	iter := object.NewCommitPreorderIter(c, nil, parentsToIgnore)
	err = iter.ForEach(func(c *object.Commit) error {
		if _, isShallow := shallowsSet[c.Hash]; isShallow {
			// The walk reached a shallow commit; history is truncated here.
			boundedByShallow = true
		}
		if c.Hash != old {
			return nil
		}

		found = true
		return storer.ErrStop
	})
	if err != nil {
		return false, err
	}
	if !found && boundedByShallow {
		// The walk was bounded by shallow markers and could not reach `old`.
		// We cannot disprove fast-forward from local data alone, so allow the
		// update. This matches the behaviour of git(1) for shallow fetches.
		return true, nil
	}
	return found, nil
}

func (r *Remote) isSupportedRefSpec(refs []config.RefSpec, caps *capability.List) error {
	var containsIsExact bool
	for _, ref := range refs {
		if ref.IsExactSHA1() {
			containsIsExact = true
		}
	}

	if !containsIsExact {
		return nil
	}

	if caps.Supports(capability.AllowReachableSHA1InWant) ||
		caps.Supports(capability.AllowTipSHA1InWant) {
		return nil
	}

	return ErrExactSHA1NotSupported
}

// followedTagWants returns the annotated tag objects to fetch so TagFollowing
// can create their refs. Like git's find_non_local_tags (builtin/fetch.c), it
// only considers advertised tags missing locally whose target is present or
// in fetching: a tag pointing at an object the fetch does not reach, such as
// a tag on a branch not fetched, is left alone.
func (r *Remote) followedTagWants(
	remoteRefs memory.ReferenceStorage,
	advertised, localRefs []*plumbing.Reference,
	fetching []plumbing.Hash,
) ([]plumbing.Hash, error) {
	peeled := make(map[string]plumbing.Hash)
	for _, ref := range advertised {
		if name, ok := strings.CutSuffix(ref.Name().String(), peeledSuffix); ok {
			peeled[name] = ref.Hash()
		}
	}
	local := make(map[plumbing.ReferenceName]bool, len(localRefs))
	for _, ref := range localRefs {
		local[ref.Name()] = true
	}
	fetched := make(map[plumbing.Hash]bool, len(fetching))
	for _, h := range fetching {
		fetched[h] = true
	}

	var wants []plumbing.Hash
	for _, ref := range remoteRefs {
		if !ref.Name().IsTag() || local[ref.Name()] || fetched[ref.Hash()] {
			continue
		}
		// A lightweight tag has no peeled entry, and no object of its own.
		target, ok := peeled[ref.Name().String()]
		if !ok {
			continue
		}
		if !fetched[target] {
			targetPresent, err := objectExists(r.s, target)
			if err != nil {
				return nil, err
			}
			if !targetPresent {
				continue
			}
		}
		tagPresent, err := objectExists(r.s, ref.Hash())
		if err != nil {
			return nil, err
		}
		if !tagPresent {
			wants = append(wants, ref.Hash())
		}
	}
	return wants, nil
}

// backfillTags fetches the tag objects to follow that the main fetch did not
// bring, e.g. because the server ignored include-tag, like git's backfill_tags
// (builtin/fetch.c).
func (r *Remote) backfillTags(
	ctx context.Context,
	cl *client.Client,
	req *transport.Request,
	sess transport.Session,
	advertised []*plumbing.Reference,
	remoteRefs memory.ReferenceStorage,
	localRefs []*plumbing.Reference,
	fetchedRefs memory.ReferenceStorage,
) (err error) {
	wants, err := r.followedTagWants(remoteRefs, advertised, localRefs, nil)
	if err != nil || len(wants) == 0 {
		return err
	}

	// The fetched refs are not stored yet but their objects are: offer them
	// as haves so the server does not send their history again.
	tips := slices.Clone(localRefs)
	for _, ref := range fetchedRefs {
		tips = append(tips, ref)
	}
	haves, err := getHaves(tips, remoteRefs, r.s, 0)
	if err != nil {
		return err
	}

	// Like git (transport.c, fetch_refs_via_pack), a connection that has
	// served a fetch is not reused: upload-pack may exit after one pack.
	if err := sess.Close(); err != nil {
		return err
	}
	sess, err = cl.Handshake(ctx, req)
	if err != nil {
		return err
	}
	defer ioutil.CheckClose(sess, &err)

	err = sess.Fetch(ctx, r.s, &transport.FetchRequest{Wants: wants, Haves: haves})
	if errors.Is(err, transport.ErrNoChange) {
		return nil
	}
	return err
}

func (r *Remote) updateLocalReferenceStorage(
	specs []config.RefSpec,
	fetchedRefs, remoteRefs memory.ReferenceStorage,
	specToRefs [][]*plumbing.Reference,
	tagMode plumbing.TagMode,
	force bool,
) (updated bool, err error) {
	forceNeeded := false

	shallows, _ := r.s.Shallow()

	for i, spec := range specs {
		for _, ref := range specToRefs[i] {
			if ref.Type() != plumbing.HashReference {
				continue
			}

			localName := spec.Dst(ref.Name())
			// If localName doesn't start with "refs/" then treat as a branch,
			// unless localName is itself a SHA-1/SHA-256 hash (as happens when
			// a caller uses a bare-hash dst such as "+<hash>:<hash>"). Creating
			// a branch named after a commit hash is always wrong and produces
			// spurious refs that confuse ResolveRevision and other callers.
			if !localName.IsUnderRefs() {
				if plumbing.IsHash(localName.String()) {
					// Bare-hash dst: the intent is to fetch the object only;
					// no local reference should be created.
					continue
				}
				localName = plumbing.NewBranchReferenceName(localName.String())
			}
			old, _ := storer.ResolveReference(r.s, localName)
			newRef := plumbing.NewHashReference(localName, ref.Hash())

			if old != nil && localName.IsTag() && old.Hash() != newRef.Hash() && !force && !spec.IsForceUpdate() {
				forceNeeded = true
				continue
			}

			// If the ref exists locally as a non-tag and force is not
			// specified, only update if the new ref is an ancestor of the old
			if old != nil && !old.Name().IsTag() && !force && !spec.IsForceUpdate() {
				ff, err := isFastForward(r.s, old.Hash(), newRef.Hash(), shallows)
				if err != nil {
					return updated, err
				}

				if !ff {
					forceNeeded = true
					continue
				}
			}

			refUpdated, err := checkAndUpdateReferenceStorerIfNeeded(r.s, newRef, old)
			if unstorableRefName(localName, ref.Name(), err) {
				continue
			}
			if err != nil {
				return updated, err
			}

			if refUpdated {
				updated = true
			}
		}
	}

	if tagMode != plumbing.NoTags {
		// Tag-following mirrors canonical git's default auto-follow: any
		// advertised tag whose target object is now present locally gets a
		// local ref (builtin/fetch.c, backfill_tags). Use the advertised refs
		// as the tag source so non-wildcard fetches -- e.g. a single-branch
		// fetch whose refspec matches no tags -- still pick up tags whose
		// targets were fetched, including tags made reachable by a deepen.
		// AllTags already pulled every tag via the refs/tags/* refspec, so
		// fetchedRefs suffices.
		tags := fetchedRefs
		if tagMode == plumbing.TagFollowing {
			tags = remoteRefs
		}
		tagUpdated, tagForceNeeded, err := r.buildFetchedTags(tags, tagMode == plumbing.AllTags, force)
		if err != nil {
			return updated, err
		}

		if tagUpdated {
			updated = true
		}
		if tagForceNeeded {
			forceNeeded = true
		}
	}

	if forceNeeded {
		err = ErrForceNeeded
	}

	return updated, err
}

func (r *Remote) buildFetchedTags(refs memory.ReferenceStorage, allTags, force bool) (updated, forceNeeded bool, err error) {
	localRefs, err := reference.References(r.s)
	if err != nil {
		return false, false, err
	}
	local := make(map[plumbing.ReferenceName]plumbing.Hash, len(localRefs))
	for _, ref := range localRefs {
		local[ref.Name()] = ref.Hash()
	}

	for _, ref := range refs {
		if !ref.Name().IsTag() {
			continue
		}

		old, exists := local[ref.Name()]
		// An auto-followed tag only creates one that is missing locally; it
		// never moves a tag that already points elsewhere.
		if exists && (old == ref.Hash() || !allTags) {
			continue
		}

		obj, err := r.s.EncodedObject(plumbing.AnyObject, ref.Hash())
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			continue
		}
		if err != nil {
			return updated, forceNeeded, err
		}
		// Like find_non_local_tags, an auto-followed tag needs its target
		// locally; AllTags creates every tag the server sent.
		if !allTags && obj.Type() == plumbing.TagObject {
			tag, err := object.DecodeTag(r.s, obj)
			if err != nil {
				return updated, forceNeeded, err
			}
			targetPresent, err := objectExists(r.s, tag.Target)
			if err != nil {
				return updated, forceNeeded, err
			}
			if !targetPresent {
				continue
			}
		}

		if exists && !force {
			forceNeeded = true
			continue
		}

		refUpdated, err := updateReferenceStorerIfNeeded(r.s, ref)
		if unstorableRefName(ref.Name(), ref.Name(), err) {
			continue
		}
		if err != nil {
			return updated, forceNeeded, err
		}

		if refUpdated {
			updated = true
		}
	}

	return updated, forceNeeded, err
}

// ListContext lists the references on the remote repository.
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects to the
// transport operations.
func (r *Remote) ListContext(ctx context.Context, o *ListOptions) (rfs []*plumbing.Reference, err error) {
	return r.list(ctx, o)
}

// List lists the references on the remote repository.
func (r *Remote) List(o *ListOptions) (rfs []*plumbing.Reference, err error) {
	timeout := o.Timeout
	// Default to the old hardcoded 10s value if a timeout is not explicitly set.
	if timeout == 0 {
		timeout = 10
	}
	if timeout < 0 {
		return nil, fmt.Errorf("invalid timeout: %d", timeout)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()
	return r.ListContext(ctx, o)
}

func (r *Remote) list(ctx context.Context, o *ListOptions) (rfs []*plumbing.Reference, err error) {
	if r.c == nil || len(r.c.URLs) == 0 {
		return nil, ErrEmptyUrls
	}

	cl, req, err := newClient(r.c.URLs[0], o.ClientOptions)
	if err != nil {
		return nil, err
	}

	req.Command = transport.UploadPackService
	req.Protocol = r.transportProtocol()
	sess, err := cl.Handshake(ctx, req)
	if err != nil {
		return nil, err
	}

	defer ioutil.CheckClose(sess, &err)

	allRefs, err := sess.GetRemoteRefs(ctx, nil)
	if err != nil {
		return nil, err
	}

	var resultRefs []*plumbing.Reference
	for _, ref := range allRefs.References {
		isPeeled := strings.HasSuffix(ref.Name().String(), peeledSuffix)
		switch o.PeelingOption {
		case IgnorePeeled:
			if !isPeeled {
				resultRefs = append(resultRefs, ref)
			}
		case OnlyPeeled:
			if isPeeled {
				resultRefs = append(resultRefs, ref)
			}
		case AppendPeeled:
			resultRefs = append(resultRefs, ref)
		}
	}

	return resultRefs, nil
}

func objectsToPush(commands []*packp.Command) []plumbing.Hash {
	objects := make([]plumbing.Hash, 0, len(commands))
	for _, cmd := range commands {
		if cmd.New.IsZero() {
			continue
		}
		objects = append(objects, cmd.New)
	}
	return objects
}

func referencesToHashes(refs storer.ReferenceStorer) ([]plumbing.Hash, error) {
	iter, err := refs.IterReferences()
	if err != nil {
		return nil, err
	}

	var hs []plumbing.Hash
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		if ref.Type() != plumbing.HashReference {
			return nil
		}

		hs = append(hs, ref.Hash())
		return nil
	})
	if err != nil {
		return nil, err
	}

	return hs, nil
}

func pushHashes(
	ctx context.Context,
	sess transport.Session,
	s storage.Storer,
	cmds []*packp.Command,
	hs []plumbing.Hash,
	allDelete bool,
	o *PushOptions,
) error {
	useRefDeltas := !sess.Capabilities().Supports(capability.OFSDelta)
	rd, wr := io.Pipe()

	config, err := s.Config()
	if err != nil {
		return err
	}

	// Set buffer size to 1 so the error message can be written when
	// ReceivePack fails. Otherwise the goroutine will be blocked writing
	// to the channel.
	done := make(chan error, 1)
	req := &transport.PushRequest{
		Commands: cmds,
		Progress: o.Progress,
		Options:  o.Options,
		Atomic:   o.Atomic,
		Quiet:    o.Quiet,
	}

	if !allDelete {
		req.Packfile = rd
		go func() {
			e := packfile.NewEncoder(wr, s, useRefDeltas)
			if _, err := e.Encode(hs, config.Pack.Window); err != nil {
				done <- wr.CloseWithError(err)
				return
			}

			done <- wr.Close()
		}()
	} else {
		close(done)
	}

	if err := sess.Push(ctx, s, req); err != nil {
		// close the pipe to unlock encode write
		_ = rd.Close()
		return err
	}

	if err := <-done; err != nil {
		return err
	}

	return nil
}

func (r *Remote) checkRequireRemoteRefs(requires []config.RefSpec, remoteRefs storer.ReferenceStorer) error {
	for _, require := range requires {
		if require.IsWildcard() {
			return fmt.Errorf("wildcards not supported in RequireRemoteRefs, got %s", require.String())
		}

		name := require.Dst("")
		remote, err := remoteRefs.Reference(name)
		if err != nil {
			return fmt.Errorf("remote ref %s required to be %s but is absent", name.String(), require.Src())
		}

		var requireHash string
		if require.IsExactSHA1() {
			requireHash = require.Src()
		} else {
			target, err := storer.ResolveReference(remoteRefs, plumbing.ReferenceName(require.Src()))
			if err != nil {
				return fmt.Errorf("could not resolve ref %s in RequireRemoteRefs", require.Src())
			}
			requireHash = target.Hash().String()
		}

		if remote.Hash().String() != requireHash {
			return fmt.Errorf("remote ref %s required to be %s but is %s", name.String(), requireHash, remote.Hash().String())
		}
	}
	return nil
}
