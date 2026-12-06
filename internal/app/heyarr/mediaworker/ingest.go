package mediaworker

import (
	"context"
	"strings"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/internal/domain/ingest"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/media/ffmpeg"
	"github.com/rarebit-one/heyarr-core/internal/media/probe"
	"github.com/rarebit-one/heyarr-core/internal/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/worker"
)

// IngestHandler runs the ingest pipeline for one ingest_artifact job.
//
// The handler is a decode and a delegation on purpose. A job handler that
// contains the logic is a job handler that cannot be tested without a queue,
// and the pipeline is the part worth testing.
func IngestHandler(p *ingest.Pipeline, probes ProbeEnqueuer) worker.HandlerFunc {
	return func(ctx context.Context, job jobs.Job) error {
		payload, err := worker.DecodePayload[ingest.Payload](job)
		if err != nil {
			return err
		}
		res, err := p.Ingest(ctx, ingest.Request{
			RootID:     payload.RootID,
			SourcePath: payload.Path,
			RelPath:    payload.RelPath,
			MIME:       payload.MIME,
		})
		if err != nil {
			return err
		}

		// §66 puts probe in the pipeline. It is enqueued here rather than run
		// there because a probe is a JOB (§75) and jobs are how roles talk
		// (invariant 4): the probe may need a capability this worker does not
		// have, in which case another worker claims it — or none does, and it
		// waits, which is ADR-0023's degrade path and not a failure.
		//
		// After the ingest, never before: a probe job for a blob whose ingest
		// then rolled back is a job that can only fail.
		if probes != nil {
			enqueueProbe(ctx, probes, res, payload.RelPath)
			// §66's pipeline, one step further: a video may carry its subtitles
			// inside the container, invisible to the caption path until they are
			// lifted into their own assets. Enqueued as a job for the same reason
			// a probe is — it needs the ffmpeg capability this worker may not
			// have, and a node without it just leaves the job pending (ADR-0023),
			// never failing the ingest.
			enqueueExtractSubtitles(ctx, probes, res, payload.MIME)
		}
		return nil
	}
}

// ProbeEnqueuer queues a probe. It is an interface so the ingest handler is
// testable without a real queue.
type ProbeEnqueuer interface {
	Enqueue(ctx context.Context, opts jobs.EnqueueOptions) (jobs.Job, error)
}

// enqueueProbe queues a probe for freshly ingested bytes.
//
// A failure to enqueue is logged and swallowed rather than failing the ingest.
// The bytes are under management, hashed, replicated and servable; losing that
// because a follow-up job could not be queued would be trading the whole asset
// for its metadata. The next scan re-enqueues it.
func enqueueProbe(ctx context.Context, probes ProbeEnqueuer, res ingest.Result, relPath string) {
	// Only media. Probing a subtitle or a cover image costs a subprocess and a
	// job slot to learn nothing — ffprobe would describe a JPEG as a one-frame
	// video stream, which is true and useless.
	if !probe.IsProbable(ingest.Ext(ingest.Base(relPath))) {
		return
	}
	// A deduplicated blob has been probed already, or has a probe pending
	// under the same dedupe key. Either way there is nothing to add.
	if res.Deduplicated {
		return
	}

	if _, err := probes.Enqueue(ctx, jobs.EnqueueOptions{
		Type:               probe.JobType,
		Payload:            probe.Payload{BlobHash: res.BlobHash, Size: res.BlobSize},
		DedupeKey:          probe.DedupeKey(res.BlobHash),
		RequiredCapability: probe.Capability,
	}); err != nil {
		// Deliberately not returned. See above.
		_ = err
	}
}

// enqueueExtractSubtitles queues an embedded-subtitle extraction for freshly
// ingested video bytes. A failure to enqueue is logged-and-swallowed for the
// same reason enqueueProbe's is: the asset is under management, and the next
// scan re-enqueues.
//
// Only videos: an audio file or a cover image has no subtitle tracks, and a
// deduplicated blob has been extracted already (or has a job pending under the
// same dedupe key) — either way there is nothing to add.
func enqueueExtractSubtitles(ctx context.Context, q ProbeEnqueuer, res ingest.Result, mime string) {
	if !strings.HasPrefix(mime, "video/") {
		return
	}
	if res.Deduplicated {
		return
	}
	if _, err := q.Enqueue(ctx, jobs.EnqueueOptions{
		Type:               ffmpeg.ExtractJobType,
		Payload:            ffmpeg.ExtractPayload{BlobHash: res.BlobHash, AssetID: res.AssetID},
		DedupeKey:          ffmpeg.ExtractDedupeKey(res.BlobHash),
		RequiredCapability: ffmpeg.Capability,
	}); err != nil {
		// Deliberately not returned. See enqueueProbe.
		_ = err
	}
}

// CASRemuxStore adapts the content-addressed store for remuxing.
//
// It is separate from CASByteStore because the two answer different questions:
// ingest asks "take this file under management", and a remux asks "where are
// these bytes, and here is a new file". Folding them together would give the
// ingest domain a path-returning method it must never use — the domain does
// not know where bytes live (§18, ADR-0006), and a method that told it would
// be an invitation.
type CASRemuxStore struct {
	store cas.Store
}

// NewCASRemuxStore adapts a CAS store for remuxing.
func NewCASRemuxStore(store cas.Store) *CASRemuxStore { return &CASRemuxStore{store: store} }

var _ RemuxStore = (*CASRemuxStore)(nil)

// SourcePath locates a blob's bytes on this filesystem.
func (a *CASRemuxStore) SourcePath(ctx context.Context, blobHash string) (string, error) {
	h, err := hashing.Parse(blobHash)
	if err != nil {
		return "", err
	}
	return a.store.LocalPath(ctx, h)
}

// Adopt takes a finished remux into the store, hashing it on the way in.
//
// Link rather than a copy: a remux output is on the same filesystem as the
// store by construction — the work directory is inside the data directory — so
// this is metadata, and it degrades down ADR-0014's ladder if it is not.
func (a *CASRemuxStore) Adopt(ctx context.Context, path string) (string, int64, error) {
	desc, err := a.store.Link(ctx, path, cas.Materialisation(ingest.Reflink))
	if err != nil {
		return "", 0, err
	}
	return desc.Hash.String(), desc.Size, nil
}
