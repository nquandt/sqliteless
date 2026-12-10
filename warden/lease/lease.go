// Package lease holds the single-writer lease for one database on a blob.
//
// The lease is an Azure blob lease on a small marker blob. A process may write
// to the database only while it holds the lease. A new owner asks the current
// owner to hand over by breaking the lease; the current owner sees its next
// renewal fail with a "breaking" error, fences its writes, syncs, and releases.
package lease

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	bloblease "github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/lease"
)

// Config names the lease blob and how it behaves.
type Config struct {
	Container string        // blob container, for example "sqliteless"
	Blob      string        // lease blob, for example "db/acme/app/lease"
	Duration  time.Duration // 15s..60s
	Renew     time.Duration // renewal interval, about Duration/3
	Margin    time.Duration // stop writing this long after the last good renewal
	Break     time.Duration // break period used when asking for a handoff
}

func (c *Config) defaults() {
	if c.Duration == 0 {
		c.Duration = 15 * time.Second
	}
	if c.Renew == 0 {
		c.Renew = c.Duration / 3
	}
	if c.Margin == 0 {
		c.Margin = c.Duration - c.Renew
	}
	if c.Break == 0 {
		c.Break = c.Duration
	}
}

// Handoff is what a departing owner records for the next one.
type Handoff struct {
	Owner    string    `json:"owner"`
	Position string    `json:"position"` // engine-specific: Litestream TXID, Postgres LSN
	At       time.Time `json:"at"`
	Clean    bool      `json:"clean"`
}

// Client talks to the container that holds lease and handoff blobs.
type Client struct {
	svc  *azblob.Client
	cfg  Config
	log  *slog.Logger
	cont *container.Client
}

// New connects with a connection string (Azurite or a real account).
func New(connStr string, cfg Config, log *slog.Logger) (*Client, error) {
	svc, err := azblob.NewClientFromConnectionString(connStr, nil)
	if err != nil {
		return nil, err
	}
	return newClient(svc, cfg, log), nil
}

// NewWithDefaultCredential uses Azure's default credential chain (managed
// identity in Container Apps; set AZURE_CLIENT_ID for a user-assigned one).
func NewWithDefaultCredential(endpoint string, cfg Config, log *slog.Logger) (*Client, error) {
	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return nil, err
	}
	svc, err := azblob.NewClient(endpoint, cred, nil)
	if err != nil {
		return nil, err
	}
	return newClient(svc, cfg, log), nil
}

func newClient(svc *azblob.Client, cfg Config, log *slog.Logger) *Client {
	cfg.defaults()
	return &Client{svc: svc, cfg: cfg, log: log, cont: svc.ServiceClient().NewContainerClient(cfg.Container)}
}

func (c *Client) blob() *blockblob.Client { return c.cont.NewBlockBlobClient(c.cfg.Blob) }
func (c *Client) handoffBlob() *blockblob.Client {
	return c.cont.NewBlockBlobClient(c.cfg.Blob + ".handoff.json")
}

// Ensure creates the container and the lease blob if they are missing.
func (c *Client) Ensure(ctx context.Context) error {
	if _, err := c.cont.Create(ctx, nil); err != nil && !bloberror.HasCode(err, bloberror.ContainerAlreadyExists) {
		// A data-plane role may not be allowed to create containers; fine if
		// the container is already there (the deployment creates it).
		if _, perr := c.cont.GetProperties(ctx, nil); perr != nil {
			return fmt.Errorf("create container: %w", err)
		}
	}
	_, err := c.blob().UploadBuffer(ctx, []byte("lease"), &blockblob.UploadBufferOptions{
		AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: to.Ptr(azcore.ETagAny)}},
	})
	if err != nil && !bloberror.HasCode(err, bloberror.BlobAlreadyExists, bloberror.ConditionNotMet, bloberror.LeaseIDMissing) {
		var re *azcore.ResponseError
		if errors.As(err, &re) && (re.StatusCode == 409 || re.StatusCode == 412) {
			return nil
		}
		return fmt.Errorf("create lease blob: %w", err)
	}
	return nil
}

// NewID returns a random lease ID (a UUID string, as Azure requires).
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// Held is a lease this process holds.
type Held struct {
	c  *Client
	lc *bloblease.BlobClient
	ID string
}

func (c *Client) leaseClient(id string) (*bloblease.BlobClient, error) {
	return bloblease.NewBlobClient(c.blob(), &bloblease.BlobClientOptions{LeaseID: to.Ptr(id)})
}

// Acquire takes the lease. If another owner holds it and takeover is true, it
// breaks the lease (asking that owner to hand over) and waits until the lease
// is free. It gives up after wait.
func (c *Client) Acquire(ctx context.Context, id string, takeover bool, wait time.Duration) (*Held, error) {
	lc, err := c.leaseClient(id)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	broke := false
	for {
		_, err := lc.AcquireLease(ctx, int32(c.cfg.Duration/time.Second), nil)
		if err == nil {
			c.log.Info("lease acquired", "blob", c.cfg.Blob, "id", id, "broke", broke)
			return &Held{c: c, lc: lc, ID: id}, nil
		}
		if !bloberror.HasCode(err, bloberror.LeaseAlreadyPresent, bloberror.LeaseIsBreakingAndCannotBeAcquired) {
			return nil, fmt.Errorf("acquire lease: %w", err)
		}
		if takeover && !broke {
			// Ask the holder to hand over. The holder notices on its next
			// renewal, fences, syncs and releases early; otherwise the lease
			// frees itself at the end of the break period.
			if _, err := lc.BreakLease(ctx, &bloblease.BlobBreakOptions{BreakPeriod: to.Ptr(int32(c.cfg.Break / time.Second))}); err != nil {
				c.log.Warn("break lease", "err", err)
			} else {
				c.log.Info("lease break requested", "blob", c.cfg.Blob, "period", c.cfg.Break)
				broke = true
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("lease still held after %s", wait)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Adopt wraps a lease ID that another process (the init container) acquired.
func (c *Client) Adopt(id string) (*Held, error) {
	lc, err := c.leaseClient(id)
	if err != nil {
		return nil, err
	}
	return &Held{c: c, lc: lc, ID: id}, nil
}

// Event is what the renew loop reports.
type Event int

const (
	// HandoffRequested: another owner broke the lease. Fence, sync, release.
	HandoffRequested Event = iota + 1
	// Lost: the lease is gone (expired, taken). Stop writing at once.
	Lost
)

func (e Event) String() string {
	switch e {
	case HandoffRequested:
		return "handoff-requested"
	case Lost:
		return "lost"
	}
	return "unknown"
}

// Keep renews the lease until ctx ends or the lease is lost. It sends one
// Event and returns. It also reports Lost if no renewal has succeeded for
// Margin, so a paused process stops writing before the lease can lapse.
func (h *Held) Keep(ctx context.Context, events chan<- Event) {
	cfg := h.c.cfg
	last := time.Now()
	t := time.NewTicker(cfg.Renew)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		rctx, cancel := context.WithTimeout(ctx, cfg.Renew)
		_, err := h.lc.RenewLease(rctx, nil)
		cancel()
		switch {
		case err == nil:
			last = time.Now()
			continue
		case ctx.Err() != nil:
			return
		case isBreaking(err):
			h.c.log.Warn("lease is being broken: handoff requested", "err", short(err))
			events <- HandoffRequested
			return
		case bloberror.HasCode(err, bloberror.LeaseIDMismatchWithLeaseOperation, bloberror.LeaseNotPresentWithLeaseOperation, bloberror.LeaseLost):
			h.c.log.Error("lease lost", "err", short(err))
			events <- Lost
			return
		}
		if time.Since(last) > cfg.Margin {
			h.c.log.Error("lease renewals failing past margin", "err", short(err))
			events <- Lost
			return
		}
		h.c.log.Warn("lease renewal failed, will retry", "err", short(err))
	}
}

func isBreaking(err error) bool {
	if bloberror.HasCode(err, bloberror.LeaseIsBrokenAndCannotBeRenewed, bloberror.LeaseIsBreakingAndCannotBeAcquired, bloberror.LeaseIsBreakingAndCannotBeChanged) {
		return true
	}
	return strings.Contains(err.Error(), "Broken") || strings.Contains(err.Error(), "Breaking")
}

func short(err error) string {
	var re *azcore.ResponseError
	if errors.As(err, &re) {
		return fmt.Sprintf("%d %s", re.StatusCode, re.ErrorCode)
	}
	return err.Error()
}

// Release gives the lease back. Valid while leased or breaking.
func (h *Held) Release(ctx context.Context) error {
	_, err := h.lc.ReleaseLease(ctx, nil)
	if err != nil {
		return fmt.Errorf("release lease: %w", err)
	}
	h.c.log.Info("lease released", "blob", h.c.cfg.Blob)
	return nil
}

// WriteHandoff records the departing owner's last durable position.
func (c *Client) WriteHandoff(ctx context.Context, ho Handoff) error {
	b, _ := json.Marshal(ho)
	_, err := c.handoffBlob().UploadBuffer(ctx, b, nil)
	return err
}

// ReadHandoff returns the last recorded handoff, or nil.
func (c *Client) ReadHandoff(ctx context.Context) (*Handoff, error) {
	resp, err := c.handoffBlob().DownloadStream(ctx, nil)
	if bloberror.HasCode(err, bloberror.BlobNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, resp.Body); err != nil {
		return nil, err
	}
	var ho Handoff
	if err := json.Unmarshal(buf.Bytes(), &ho); err != nil {
		return nil, err
	}
	return &ho, nil
}
