package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/ap"
	"github.com/devgianlu/go-librespot/dealer"
	"github.com/devgianlu/go-librespot/ma"
	connectpb "github.com/devgianlu/go-librespot/proto/spotify/connectstate"
	extmetadatapb "github.com/devgianlu/go-librespot/proto/spotify/extendedmetadata"
	metadatapb "github.com/devgianlu/go-librespot/proto/spotify/metadata"
	"github.com/devgianlu/go-librespot/session"
)

// MaxStateVolume is the maximum volume value used in Spotify connect state
const MaxStateVolume = 65535

type AppPlayer struct {
	app  *App
	sess *session.Session

	stop   chan struct{}
	logout chan *AppPlayer

	spotConnId string

	registerGen       atomic.Uint64
	registered        atomic.Bool
	heartbeatInFlight atomic.Bool
	clusterCh         chan *connectpb.Cluster

	prodInfo    *ProductInfo
	countryCode *string

	hasSpotConnId          bool
	hasInitialConnectState bool
	hasCountryCode         bool
	playbackReadyCh        chan struct{}
	playbackReadyOnce      sync.Once

	state *State

	// clockEst learns the local-vs-server clock offset from cluster deliveries
	// so stale snapshots can be aged correctly without trusting wall time.
	clockEst       clockOffsetEstimator
	clockEstSeeded bool
	// lastSampledClusterTs dedupes estimator samples: redelivered snapshots
	// share a Timestamp and must not count as fresh clock evidence
	lastSampledClusterTs int64

	// issue #134: Music Assistant observer state (player_ma.go). Touched
	// exclusively from the Run() goroutine (poll tick + request cases), so
	// deliberately lock-free - see the player_ma.go header.
	maActivePlayerId  string // selected MA player, via POST /ma/player/select
	maOwnsRemoteState bool   // remoteState reflects an MA poll, not a cluster
	maClient          *ma.Client
	maClientURL       string
	maClientToken     string
	maPollFailing     bool
	prefetchTimer     *time.Timer

	// issue #138: cache of the MA upcoming-queue list - one entry, keyed by
	// (queue id | current index | item count | current uri), because the poll
	// runs 1/s while the live queue tail only changes per track transition;
	// an autoplay batch append bumps the item count and invalidates (defect
	// C - the list comes from player_queues/items, see maUpcomingTracks).
	// Touched exclusively from the Run() goroutine like the other ma* fields.
	maUpcomingKey    string
	maUpcomingCached []QueueTrack

	// issue #138 (defects 1+2): the last-song source for a SELECTED MA
	// player that goes idle/stopped. maLastActiveState is refreshed on every
	// live (non-idle) poll; maIdleLogFallback is the lazily fetched per-queue
	// playlog entry for a selection that started idle (never seen live). Both
	// are reset when the selection CHANGES so each speaker's "last song" comes
	// from its own state/log. Touched exclusively from the Run() goroutine.
	maLastActiveState   *RemoteState
	maIdleLogFallback   *RemoteState
	maIdleLogTriedFor   string // player id already asked for a playlog (failure guard)
	maLastPlaybackState string // raw MA playback state of the selection ("idle"/"paused"/...) - defect A

	// issue #138 (defect B): the flattened playlist list, WARMED in the
	// background so /ma/playlists never has to wait on a cold browse and can
	// serve it stale-while-error. Unlike the other ma* fields this one is
	// shared between the Run() goroutine (warmup) and the request path
	// (handler + its warmup goroutine) - guarded by maPlaylistMu, same
	// precedent as queueExpandMu.
	maPlaylistMu       sync.Mutex
	maPlaylistCache    []MaPlaylist
	maPlaylistCachedAt time.Time
	maPlaylistWarming  bool

	// lyricsProvider handles fetching lyrics from primary + LRCLIB sources
	lyricsProvider *LyricsProvider

	// queueResolver fills in artist/album names for queue entries
	queueResolver   *queueResolver
	queueResolvedCh chan struct{}

	// bug32: the Connect cluster payload only carries a short preview of the
	// upcoming queue; these back expandQueue, which derives the full queue
	// from the active context's track list (validated against the preview)
	queueExpandMu       sync.Mutex
	queueExpandCache    map[string]queueExpandCacheEntry
	queueExpandInFlight map[string]struct{}
	queueExpandedCh     chan queueExpandResult
	// swappable in tests (nil = the real (*AppPlayer).queueExpandPage);
	// asLibrary selects the fetch route (see queueExpandFetchOp)
	queueExpandPageFn func(ctx context.Context, contextUri string, offset, limit int, asLibrary bool) ([]any, int, error)

	// issue #56 (real playlist context): single-flight guard for the background
	// liked-songs playlist-URI resolver — app start (Run), an OAuth re-pair and
	// the opportunistic me/playlists scan may all trigger it, but only one loop
	// runs per player; reset when the loop finishes so a later trigger can start
	// a fresh one.
	likedPlaylistURIRunning atomic.Bool

	// issue #56 (real playlist context): pacing of the background resolver,
	// swappable in tests (zero values = the production defaults below)
	likedPlaylistBudget       time.Duration
	likedPlaylistInitialDelay time.Duration
	likedPlaylistMaxDelay     time.Duration

	// issue #56 (real playlist context): the bounded first-library-track fetch
	// behind the standalone-playback fallback, swappable in tests
	// (nil = the real libraryTracksPage(0, 1))
	libraryFirstTrackFn func(ctx context.Context) (string, error)

	// likedPlaylistCountFn validates a candidate liked-playlist uri with the
	// pathfinder count query; nil in production (→ fetchPlaylistCount), swapped
	// by the dealer-push tests for the seam.
	likedPlaylistCountFn func(ctx context.Context, uri string) (int, bool)

	// likedPlaylistFormatFn returns the playlistV2.format of a candidate
	// liked-playlist uri (issue #15 discriminator: only "liked-songs" passes);
	// nil in production (→ fetchPlaylistFormat), swapped by tests.
	likedPlaylistFormatFn func(ctx context.Context, uri string) (string, bool)

	// lookupChildEntitiesFn issues the secondary liked-playlist discovery probe
	// (issue #15); nil in production → pathfinderQueryEx on the live session.
	lookupChildEntitiesFn func(ctx context.Context) ([]byte, error)

	// issue #84: replaces one resolution attempt inside the background
	// resolver loop; nil in production → fetchAndValidateLikedPlaylistURI.
	fetchAndValidateLikedPlaylistURIFn func(ctx context.Context) string

	// issue #56: set while the current session is a liked-songs context —
	// queue expansion of that session pages library tracks even if the
	// Connect state reports a playlist-shaped context id for it. Cleared on
	// every new play request.
	likedSessionActive atomic.Bool

	// swappable in tests (nil = the real (*AppPlayer).sendDeviceCommand)
	sendDeviceCommandFn func(ctx context.Context, deviceId, deviceName string, cmd connectCommand) error

	// async artist/album resolution
	metaResolvedCh       chan resolvedTrackMeta
	metaResolveInFlight  string
	metaResolveFailedUri string

	// in-memory cache of playlist track counts (uri -> entry), for the
	// locally-served /web-api/me/playlists endpoint
	playlistCountMu    sync.Mutex
	playlistCountCache map[string]playlistCountEntry
	// libraryRemintAt is the UnixNano of the last forced remint from a /library route
	libraryRemintAt atomic.Int64
}

type resolvedTrackMeta struct {
	uri      string
	name     string
	artist   string
	album    string
	imageUrl string
}

func (p *AppPlayer) playbackReady() bool {
	select {
	case <-p.playbackReadyCh:
		return true
	default:
		return false
	}
}

func (p *AppPlayer) notifyPlaybackReadyIfNeeded() {
	if !p.hasSpotConnId || !p.hasInitialConnectState || !p.hasCountryCode {
		return
	}

	p.playbackReadyOnce.Do(func() {
		close(p.playbackReadyCh)
		p.app.server.Emit(&ApiEvent{Type: ApiEventTypePlaybackReady})
	})
}

func (p *AppPlayer) handleAccesspointPacket(pktType ap.PacketType, payload []byte) error {
	switch pktType {
	case ap.PacketTypeProductInfo:
		var prod ProductInfo
		if err := xml.Unmarshal(payload, &prod); err != nil {
			return fmt.Errorf("failed umarshalling ProductInfo: %w", err)
		}

		if len(prod.Products) != 1 {
			return fmt.Errorf("invalid ProductInfo")
		}

		p.prodInfo = &prod
		return nil
	case ap.PacketTypeCountryCode:
		*p.countryCode = string(payload)
		p.hasCountryCode = true
		p.notifyPlaybackReadyIfNeeded()
		return nil
	default:
		return nil
	}
}

// registerAsync registers this device with the connect cluster
func (p *AppPlayer) registerAsync(connId string, gen uint64) {
	waits := []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second}
	const slowRetry = 30 * time.Second

	for attempt := 0; ; attempt++ {
		wait := slowRetry
		if attempt < len(waits) {
			wait = waits[attempt]
		}
		if wait > 0 {
			time.Sleep(wait)
		}

		// superseded by a newer connection-id
		if p.registerGen.Load() != gen || p.app.currentPlayer.Load() != p {
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		cluster, err := p.putConnectState(ctx, connId, connectpb.PutStateReason_NEW_DEVICE)
		cancel()
		if err == nil {
			if p.registerGen.Load() == gen {
				p.registered.Store(true)
				// the registration response carries the current cluster
				p.injectCluster(cluster)
			}
			if attempt > 0 {
				p.app.log.Debugf("connect state put landed on attempt %d", attempt+1)
			}
			return
		}

		// warn through the fast ladder
		if attempt < len(waits) {
			p.app.log.WithError(err).Warnf("connect state put failed (attempt %d), retrying", attempt+1)
		} else {
			p.app.log.WithError(err).Debugf("connect state put failed (attempt %d), retrying in %s", attempt+1, slowRetry)
		}
	}
}

// connectStateHeartbeatInterval keeps our cluster registration alive
const connectStateHeartbeatInterval = 4 * time.Minute

// connectDevicePollInterval how often the account-wide Connect device list is
// re-fetched from the Web API (GET /me/player/devices). issue #127. Failures
// (notably Spotify's 429) back off exponentially up to connectDevicePollMax,
// so a rate-limited account is not hammered and can actually recover.
const (
	connectDevicePollInterval = 5 * time.Minute
	connectDevicePollMax      = 30 * time.Minute
)

// connectDeviceRememberTTL how long a device stays selectable after its last
// live-cluster sighting; it is the cache fallback while the account-wide Web
// API list is unavailable (e.g. rate limited). issue #127.
const connectDeviceRememberTTL = 30 * 24 * time.Hour

// heartbeatConnectState re-puts our connect state periodically
func (p *AppPlayer) heartbeatConnectState() {
	if !p.hasSpotConnId || !p.registered.Load() {
		// registerAsync is still retrying, don't pile on
		return
	}
	if !p.heartbeatInFlight.CompareAndSwap(false, true) {
		return
	}

	connId, gen := p.spotConnId, p.registerGen.Load()
	go func() {
		defer p.heartbeatInFlight.Store(false)

		for attempt := 1; attempt <= 2; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			cluster, err := p.putConnectState(ctx, connId, connectpb.PutStateReason_NEW_DEVICE)
			cancel()
			if err == nil {
				p.app.log.Tracef("connect state heartbeat ok")
				// keep the device list fresh even if no dealer push arrived
				if p.registerGen.Load() == gen {
					p.injectCluster(cluster)
				}
				return
			}

			// a newer connection-id took over, its registerAsync owns recovery now
			if p.registerGen.Load() != gen || p.app.currentPlayer.Load() != p {
				return
			}

			p.app.log.WithError(err).Warnf("connect state heartbeat failed (attempt %d)", attempt)
			if attempt == 1 {
				time.Sleep(5 * time.Second)
			}
		}

		p.registered.Store(false)
		p.sess.Dealer().ForceReconnect()
	}()
}

func (p *AppPlayer) handleDealerMessage(ctx context.Context, msg dealer.Message) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if strings.HasPrefix(msg.Uri, "hm://pusher/v1/connections/") {
		p.spotConnId = msg.Headers["Spotify-Connection-Id"]
		p.hasSpotConnId = p.spotConnId != ""
		if len(p.spotConnId) >= 32 {
			p.app.log.Debugf("received connection id: %s...%s", p.spotConnId[:16], p.spotConnId[len(p.spotConnId)-16:])
		} else {
			p.app.log.Debugf("received connection id (%d bytes)", len(p.spotConnId))
		}

		// a fresh connection-id voids any previous registration
		p.app.log.Infof("dealer connection-id received (%d bytes), re-registering with connect cluster", len(p.spotConnId))
		p.registered.Store(false)
		go p.registerAsync(p.spotConnId, p.registerGen.Add(1))

		p.hasInitialConnectState = true
		p.notifyPlaybackReadyIfNeeded()
		return nil
	} else if strings.HasPrefix(msg.Uri, "hm://connect-state/v1/cluster") {
		var clusterUpdate connectpb.ClusterUpdate
		if err := proto.Unmarshal(msg.Payload, &clusterUpdate); err != nil {
			return fmt.Errorf("failed unmarshalling ClusterUpdate: %w", err)
		}

		p.handleCluster(ctx, clusterUpdate.Cluster)
		return nil
	} else if strings.HasPrefix(msg.Uri, "hm://playlist/") {
		payloadLog := string(msg.Payload)
		if len(payloadLog) > 300 {
			payloadLog = payloadLog[:300] + "... (truncated)"
		}
		p.app.log.Debugf("dealer playlist push, uri: %s, payload: %s", msg.Uri, payloadLog)

		if uri := p.resolveLikedPlaylistFromDealerPush(ctx, msg); uri != "" {
			p.app.log.Infof("play: liked-playlist uri obtained from dealer push %s (uri=%s)", uri, msg.Uri)
		}
		return nil
	}

	p.app.log.Debugf("skipping dealer message, uri: %s", msg.Uri)
	return nil
}

// handleCluster applies a Cluster snapshot
func (p *AppPlayer) handleCluster(ctx context.Context, cluster *connectpb.Cluster) {
	if cluster == nil {
		return
	}

	activeDeviceId := cluster.ActiveDeviceId

	// snapshot the selectable device list
	p.updateConnectDevices(cluster)

	// issue #134: while the Music Assistant backend is active, the MA poll
	// is the single source of truth for remoteState - the Spotify cluster
	// must neither clobber it nor clear it while MA playback runs. The
	// device-list cache above stays fresh for a later switch back.
	if p.maModeActive() {
		return
	}

	// "is anything active" signal is ActiveDeviceId
	switch {
	case activeDeviceId == p.app.deviceId:
		// ignore we cannot playback on the car thing
	case activeDeviceId == "":
		// nothing is active anywhere so we go idle.
		p.clearActiveDevice()
	case cluster.PlayerState != nil:
		p.updateRemoteState(ctx, cluster)
	}
}

// injectCluster hands a Cluster from a put_state response
func (p *AppPlayer) injectCluster(cluster *connectpb.Cluster) {
	if cluster == nil {
		return
	}
	select {
	case p.clusterCh <- cluster:
	default:
		// drop the previous queued snapshot in favour of this newer one
		select {
		case <-p.clusterCh:
		default:
		}
		select {
		case p.clusterCh <- cluster:
		default:
		}
	}
}

func (p *AppPlayer) handleDealerRequest(ctx context.Context, req dealer.Request) error {
	// Observer mode: reject all player commands
	p.app.log.Debugf("observer mode: rejecting player command %s from %s",
		req.Payload.Command.Endpoint, req.Payload.SentByDeviceId)
	return nil
}

// updateRemoteState pulls active device state from a cluster + stores it
func clusterToRemoteState(cluster *connectpb.Cluster) *RemoteState {
	if cluster == nil || cluster.PlayerState == nil {
		return nil
	}

	ps := cluster.PlayerState
	track := ps.Track

	activeDeviceId := cluster.ActiveDeviceId
	var deviceName, deviceType string
	var volume uint32
	var volumeDisabled bool
	var volumeSteps int32
	if dev, ok := cluster.Device[activeDeviceId]; ok {
		deviceName = dev.Name
		deviceType = dev.DeviceType.String()
		volume = dev.Volume
		if dev.Capabilities != nil {
			volumeDisabled = dev.Capabilities.DisableVolume
			volumeSteps = dev.Capabilities.VolumeSteps
		}
	}

	trackUri := ""
	trackName := ""
	imageUrl := ""
	contextUri := ""
	var rawMeta map[string]string

	if track != nil {
		trackUri = track.Uri
		if track.Metadata != nil {
			trackName = track.Metadata["title"]
			rawMeta = track.Metadata
			// all rotated Connect image keys (bug33), same lookup the queue
			// projection uses (bug42)
			imageUrl = firstConnectImage(track.Metadata)
		}
	}

	if ps.ContextUri != "" {
		contextUri = ps.ContextUri
	}

	var contextName string
	if ps.ContextMetadata != nil {
		contextName = ps.ContextMetadata["context_description"]
	}

	rs := &RemoteState{
		DeviceId:              activeDeviceId,
		DeviceName:            deviceName,
		DeviceType:            deviceType,
		TrackUri:              trackUri,
		TrackName:             trackName,
		TrackImageUrl:         imageUrl,
		ContextUri:            contextUri,
		ContextName:           contextName,
		Duration:              int64(ps.Duration),
		PositionAsOfTimestamp: ps.PositionAsOfTimestamp,
		Timestamp:             ps.Timestamp,
		IsPlaying:             !ps.IsPaused && ps.IsPlaying,
		IsPaused:              ps.IsPaused,
		PlaybackSpeed:         ps.PlaybackSpeed,
		Volume:                volume,
		VolumeDisabled:        volumeDisabled,
		VolumeSteps:           volumeSteps,
		ShuffleContext:        ps.Options != nil && ps.Options.ShufflingContext,
		SmartShuffle:          deriveSmartShuffle(ps.Options),
		RepeatContext:         ps.Options != nil && ps.Options.RepeatingContext,
		RepeatTrack:           ps.Options != nil && ps.Options.RepeatingTrack,
		DisallowSkipPrev:      ps.Restrictions != nil && len(ps.Restrictions.DisallowSkippingPrevReasons) > 0,
		DisallowSkipNext:      ps.Restrictions != nil && len(ps.Restrictions.DisallowSkippingNextReasons) > 0,
		DisallowSeek:          ps.Restrictions != nil && len(ps.Restrictions.DisallowSeekingReasons) > 0,
		PrevTracks:            projectQueue(ps.PrevTracks, QueueLimit),
		NextTracks:            projectQueue(ps.NextTracks, QueueLimit),
		RawMetadata:           rawMeta,
	}
	now := time.Now()
	rs.ReceivedAt = now
	rs.ReceivedAtWallMs = now.UnixMilli()
	rs.Position = rs.RemotePosition()
	return rs
}

// smartShuffleModeKey is the authoritative key inside
// ContextPlayerOptions.Modes carrying the smart-shuffle state. Wire fact from
// issue #39 (verified against a live capture of an active smart-shuffle
// state and the write-side set_options command): while smart shuffle is ON
// the desktop client publishes modes={context_enhancement:"RECOMMENDATION",
// jam:"off"}; with it off the same key reads "NONE".
const smartShuffleModeKey = "context_enhancement"

// deriveSmartShuffle reads the smart-shuffle flag from the Connect state.
// Only options.Modes["context_enhancement"] == "RECOMMENDATION" counts as on;
// anything else — "NONE", another value, an absent key, or no Modes map at
// all — means off.
func deriveSmartShuffle(options *connectpb.ContextPlayerOptions) bool {
	if options == nil {
		return false
	}
	return options.Modes[smartShuffleModeKey] == "RECOMMENDATION"
}

const clockSyncedFlag = "/run/clock_synced"

func (p *AppPlayer) noteClusterTiming(rs *RemoteState) {
	if !p.clockEstSeeded {
		if _, err := os.Stat(clockSyncedFlag); err != nil {
			rs.Position = rs.RemotePosition()
			return
		}
		p.clockEst.add(0)
		p.clockEstSeeded = true
	}
	if rs.Timestamp > 0 && rs.Timestamp != p.lastSampledClusterTs {
		p.clockEst.add(rs.ReceivedAtWallMs - rs.Timestamp)
		p.lastSampledClusterTs = rs.Timestamp
	}
	if off, ok := p.clockEst.offset(); ok {
		rs.clockOffsetMs = off
		rs.offsetKnown = true
	}
	rs.Position = rs.RemotePosition()
}

func (p *AppPlayer) updateRemoteState(ctx context.Context, cluster *connectpb.Cluster) {
	rs := clusterToRemoteState(cluster)
	if rs == nil {
		return
	}
	// bug32: the Connect cluster payload only carries a short preview of the
	// upcoming queue; expand it from the active context's track list when the
	// queue is derivable (non-shuffle playlist / Liked Songs)
	p.expandQueue(rs)
	p.noteClusterTiming(rs)
	if dev, ok := cluster.Device[rs.DeviceId]; ok {
		rs.DeviceName = p.deviceDisplayName(rs.DeviceId, dev)
		// issue #39: Modes map says smart shuffle but the active device
		// doesn't advertise the capability — note it for the on-device spike
		if rs.SmartShuffle && dev.Capabilities != nil && !dev.Capabilities.SupportsSmartShuffleMode {
			p.app.log.Debugf("cluster: smart shuffle active on %q but device does not advertise supports_smart_shuffle_mode", rs.DeviceId)
		}
		// issue #39 spike instrumentation: log the state echo only on
		// transitions (never per poll) so the on-device test can confirm
		// whether Spotify accepts/reverts the smart flag.
		if prev := p.state.remoteState; prev != nil && prev.SmartShuffle != rs.SmartShuffle {
			p.app.log.Debugf("cluster: smart shuffle state echo on %q: %v -> %v", rs.DeviceId, prev.SmartShuffle, rs.SmartShuffle)
		}
	}
	track := cluster.PlayerState.Track
	if prev := p.state.remoteState; prev != nil && prev.TrackUri == rs.TrackUri {
		delta := rs.RemotePosition() - prev.RemotePosition()
		staleMs := rs.ReceivedAtWallMs - rs.Timestamp - rs.clockOffsetMs
		if delta < -1500 && staleMs > 5000 {
			// a backward jump sourced from a STALE snapshot is the rewind
			// bug; a fresh-timestamp regression is just the user seeking back
			p.app.log.Warnf("cluster: position regressed %dms on %q (posAsOf %d->%d ts %d->%d stale %dms playing=%v paused=%v)",
				delta, rs.TrackUri, prev.PositionAsOfTimestamp, rs.PositionAsOfTimestamp,
				prev.Timestamp, rs.Timestamp, staleMs, rs.IsPlaying, rs.IsPaused)
		} else {
			p.app.log.Debugf("cluster: apply %q pos %dms (delta %+dms posAsOf %d ts %d)",
				rs.TrackUri, rs.RemotePosition(), delta, rs.PositionAsOfTimestamp, rs.Timestamp)
		}
	} else {
		p.app.log.Debugf("cluster: apply new track %q pos %dms (posAsOf %d ts %d playing=%v)",
			rs.TrackUri, rs.RemotePosition(), rs.PositionAsOfTimestamp, rs.Timestamp, rs.IsPlaying)
	}

	// Fill in any cached artist/album for the queue entries (issue #50:
	// cover art for the first-N cards too — see applyArtBackfill). The art
	// pass runs first so a card missing both text and cover lands in
	// artNext: it gets batched for text AND gets the web api fallback when
	// the batch carries no image (Connect sparse metadata is exactly that).
	if p.queueResolver != nil {
		artNext := p.queueResolver.applyArtBackfill(rs.NextTracks, true)
		needNext := p.queueResolver.applyCache(rs.NextTracks)
		needPrev := p.queueResolver.applyCache(rs.PrevTracks)
		fetch := append(append(append([]string{}, needNext...), needPrev...), artNext...)
		if len(fetch) > 0 {
			p.queueResolver.ResolveAsync(fetch, artNext)
		}
	}

	// Resolve artist and album from track metadata or spclient.
	// Unofficial connect devices often send a bare URI with empty metadata
	artistName := ""
	albumName := ""
	if track != nil && track.Metadata != nil {
		artistName = track.Metadata["artist_name"]
		albumName = track.Metadata["album_title"]
	}

	if rs.TrackUri != "" && (artistName == "" || rs.TrackName == "" || rs.TrackImageUrl == "") {
		spotId, err := librespot.SpotifyIdFromUri(rs.TrackUri)
		if err == nil && spotId != nil {
			// carry anything already resolved for this same track
			if prevState := p.state.remoteState; prevState != nil && prevState.TrackUri == rs.TrackUri {
				if artistName == "" && prevState.TrackArtist != "" {
					artistName = prevState.TrackArtist
					if albumName == "" {
						albumName = prevState.TrackAlbum
					}
				}
				if rs.TrackName == "" {
					rs.TrackName = prevState.TrackName
				}
				if rs.TrackImageUrl == "" {
					rs.TrackImageUrl = prevState.TrackImageUrl
				}
			}
			if artistName == "" && p.queueResolver != nil {
				if a, alb, ok := p.queueResolver.lookup(rs.TrackUri); ok {
					artistName, albumName = a, alb
				}
			}
			if artistName == "" || rs.TrackName == "" || rs.TrackImageUrl == "" {
				// resolve via spclient WITHOUT blocking the run loop
				p.resolveCurrentTrackMetaAsync(rs.TrackUri, *spotId)
			}
		}
	}

	rs.TrackArtist = artistName
	rs.TrackAlbum = firstNonEmpty(albumName, rs.RawMetadata["album_title"])

	prevState := p.state.remoteState
	trackChanged := prevState == nil || prevState.TrackUri != rs.TrackUri

	p.state.remoteState = rs
	// a cluster-owned state replaces any MA-owned one (issue #134)
	p.maOwnsRemoteState = false
	// remember the active device
	if rs.DeviceId != "" {
		p.state.lastActiveDeviceId = rs.DeviceId
		p.state.lastActiveDeviceName = rs.DeviceName
	}

	if v := p.app.voice; v != nil {
		v.notifyPlayback(rs.IsPlaying && !rs.IsPaused)
	}

	if trackChanged {
		p.app.log.Debugf("observer: track changed to %q by %s on %s", rs.TrackName, rs.TrackArtist, rs.DeviceName)
		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypeObserverTrackChanged,
			Data: rs,
		})
	} else {
		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypeObserverStateChanged,
			Data: rs,
		})
	}
}

// ConnectDevice is a selectable Spotify Connect device
type ConnectDevice struct {
	Id             string `json:"id"`
	Name           string `json:"name"`
	Type           string `json:"type"`
	Volume         uint32 `json:"volume"`
	VolumeSteps    int32  `json:"volume_steps"`
	VolumeDisabled bool   `json:"volume_disabled"`
	IsActive       bool   `json:"is_active"`
	IsOffline      bool   `json:"is_offline"`
	CanTransfer    bool   `json:"can_transfer"`
}

// knownConnectDevice is one entry of the account-wide Web API device list
// (GET /me/player/devices), kept by id. issue #127.
type knownConnectDevice struct {
	name     string
	typ      string // Connect device type name ("AVR", "GROUP", ...)
	isActive bool
}

// deviceTypeGroup marks multi-room groups from the Web API list; the Connect
// protocol has no group device type of its own.
const deviceTypeGroup = "GROUP"

// rememberedConnectDevice is a live-cluster sighting; it keeps idle speakers
// and renamed group leaders selectable after they age out of the cluster.
// issue #127.
type rememberedConnectDevice struct {
	name     string
	typ      string
	lastSeen time.Time
}

// defaultDeviceIdFromSettings reads the "default_device_id" field from the
// UI settings blob. Returns empty string when unset or invalid.
func defaultDeviceIdFromSettings(raw json.RawMessage) string {
	if raw == nil {
		return ""
	}
	var s struct {
		DefaultDeviceId *string `json:"default_device_id"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	if s.DefaultDeviceId == nil || *s.DefaultDeviceId == "" {
		return ""
	}
	return *s.DefaultDeviceId
}

// resolveTargetDevice determines the target device for player commands.
// It returns (deviceId, deviceName, isOffline) where:
//   - if default_device_id is set and available: returns that device
//   - if default_device_id is set but offline: returns it with isOffline=true
//   - if default_device_id is unset or not in list: falls back to active device
func (p *AppPlayer) resolveTargetDevice() (deviceId, deviceName string, isOffline bool) {
	defaultId := defaultDeviceIdFromSettings(p.app.state.Settings)
	if defaultId == "" {
		// no default configured — keep existing behaviour (active device)
		rs := p.state.remoteState
		if rs != nil && rs.DeviceId != "" {
			return rs.DeviceId, rs.DeviceName, false
		}
		return "", "", false
	}

	// default is set — look it up in the connect device list
	for _, d := range p.state.connectDevices {
		if d.Id == defaultId {
			return d.Id, d.Name, d.IsOffline
		}
	}

	// default device not in current list — fall back to active device
	rs := p.state.remoteState
	if rs != nil && rs.DeviceId != "" {
		return rs.DeviceId, rs.DeviceName, false
	}
	return "", "", false
}

// transferIfNeeded transfers playback to the default device if it differs
// from the currently active device. Returns true if a transfer was performed.
func (p *AppPlayer) transferIfNeeded(ctx context.Context) bool {
	defaultId := defaultDeviceIdFromSettings(p.app.state.Settings)
	if defaultId == "" {
		return false
	}
	rs := p.state.remoteState
	if rs == nil || rs.DeviceId == "" {
		return false
	}
	if rs.DeviceId == defaultId {
		return false
	}
	p.app.log.Infof("transfer: active=%s default=%s — transferring playback", rs.DeviceId, defaultId)
	if err := p.sendTransfer(ctx, defaultId); err != nil {
		p.app.log.Warnf("transfer to default device %s failed: %v", defaultId, err)
		return false
	}
	return true
}

func looksLikeDeviceId(s string) bool {
	if len(s) < 16 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r >= 'A' && r <= 'F', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// the best human readable name a DeviceInfo offers
func friendlyDeviceName(d *connectpb.DeviceInfo) string {
	if alias, ok := d.DeviceAliases[d.SelectedAliasId]; ok && alias.GetDisplayName() != "" {
		return alias.GetDisplayName()
	}
	var bestId uint32
	best := ""
	for id, alias := range d.DeviceAliases {
		if alias.GetDisplayName() != "" && (best == "" || id < bestId) {
			best, bestId = alias.GetDisplayName(), id
		}
	}
	if best != "" {
		return best
	}
	if d.Name != "" && !looksLikeDeviceId(d.Name) {
		return d.Name
	}
	if s := strings.TrimSpace(d.Brand + " " + d.Model); s != "" && !looksLikeDeviceId(s) {
		return s
	}
	return ""
}

// resolves a display name remembering the last good one per device id
func (p *AppPlayer) deviceDisplayName(id string, d *connectpb.DeviceInfo) string {
	if name := friendlyDeviceName(d); name != "" {
		if p.state.connectDeviceNames == nil {
			p.state.connectDeviceNames = map[string]string{}
		}
		p.state.connectDeviceNames[id] = name
		return name
	}
	if cached := p.state.connectDeviceNames[id]; cached != "" {
		return cached
	}
	return d.Name
}

// snapshots the selectable connect devices from a cluster
func (p *AppPlayer) updateConnectDevices(cluster *connectpb.Cluster) {
	activeDeviceId := cluster.ActiveDeviceId
	p.rememberClusterSightings(cluster)
	devs := make([]ConnectDevice, 0, len(cluster.Device))
	for id, d := range cluster.Device {
		if id == p.app.deviceId {
			continue
		}
		// ghost/stale cluster entries aren't selectable, don't list them
		if d.IsOffline && id != activeDeviceId {
			continue
		}
		cd := ConnectDevice{
			Id:          id,
			Name:        p.deviceDisplayName(id, d),
			Type:        d.DeviceType.String(),
			Volume:      d.Volume,
			IsActive:    id == activeDeviceId,
			IsOffline:   d.IsOffline,
			CanTransfer: len(d.DisallowTransferReasons) == 0,
		}
		if d.Capabilities != nil {
			cd.VolumeSteps = d.Capabilities.VolumeSteps
			cd.VolumeDisabled = d.Capabilities.DisableVolume
		}
		// multi-room groups have no device type of their own in the Connect
		// protocol; when the Web API list identifies the entry as a group,
		// prefer its name and mark it for the UI's group icon. issue #127
		if k, ok := p.state.knownConnectDevices[id]; ok && k.typ == deviceTypeGroup {
			cd.Name = k.name
			cd.Type = deviceTypeGroup
		}
		devs = append(devs, cd)
	}
	p.state.clusterDevices = devs
	p.state.clusterActiveDeviceId = activeDeviceId
	p.publishConnectDevices()
}

// rememberClusterSightings records every cluster entry — including offline
// ghosts — per device id and expires sightings older than
// connectDeviceRememberTTL. issue #127.
func (p *AppPlayer) rememberClusterSightings(cluster *connectpb.Cluster) {
	if p.state.rememberedConnectDevices == nil {
		p.state.rememberedConnectDevices = map[string]rememberedConnectDevice{}
	}
	now := time.Now()
	for id, d := range cluster.Device {
		if id == p.app.deviceId {
			continue
		}
		re := rememberedConnectDevice{
			name:     p.deviceDisplayName(id, d),
			typ:      d.DeviceType.String(),
			lastSeen: now,
		}
		// multi-room groups have no device type of their own in the Connect
		// protocol; remember the Web API identification so the UI keeps its
		// group icon while the entry lives only in the cache. issue #127
		if k, ok := p.state.knownConnectDevices[id]; ok && k.typ == deviceTypeGroup {
			re.name = k.name
			re.typ = deviceTypeGroup
		}
		p.state.rememberedConnectDevices[id] = re
	}
	cutoff := now.Add(-connectDeviceRememberTTL)
	for id, re := range p.state.rememberedConnectDevices {
		if re.lastSeen.Before(cutoff) {
			delete(p.state.rememberedConnectDevices, id)
		}
	}
}

// publishConnectDevices merges the live cluster snapshot with the account-wide
// Web API device list and emits an event when the shape changes.
//
// The live cluster only carries devices that are currently registered with
// Spotify; idle speakers age out of it (DEVICES_DISAPPEARED), which made them
// vanish from the picker. The Web API list keeps them selectable: a transfer
// to such a device re-registers it, exactly like tapping one in the official
// app. issue #127.
// A third source keeps recently seen devices (sightings cache) selectable
// while the Web API list is unavailable. issue #127.
func (p *AppPlayer) publishConnectDevices() {
	devs := make([]ConnectDevice, 0, len(p.state.clusterDevices)+len(p.state.knownConnectDevices)+len(p.state.rememberedConnectDevices))
	devs = append(devs, p.state.clusterDevices...)
	inCluster := make(map[string]bool, len(p.state.clusterDevices))
	for _, d := range p.state.clusterDevices {
		inCluster[d.Id] = true
	}
	for id, k := range p.state.knownConnectDevices {
		if id == p.app.deviceId || inCluster[id] {
			continue
		}
		active := id == p.state.clusterActiveDeviceId || k.isActive
		devs = append(devs, ConnectDevice{
			Id:          id,
			Name:        k.name,
			Type:        k.typ,
			IsActive:    active,
			IsOffline:   !active,
			CanTransfer: true,
		})
	}
	for id, re := range p.state.rememberedConnectDevices {
		if id == p.app.deviceId || inCluster[id] {
			continue
		}
		// a Web API entry for the same id carries fresher account-wide data
		if _, ok := p.state.knownConnectDevices[id]; ok {
			continue
		}
		active := id == p.state.clusterActiveDeviceId
		devs = append(devs, ConnectDevice{
			Id:          id,
			Name:        re.name,
			Type:        re.typ,
			IsActive:    active,
			IsOffline:   !active,
			CanTransfer: true,
		})
	}
	// active device first, then alphabetical
	sort.Slice(devs, func(i, j int) bool {
		if devs[i].IsActive != devs[j].IsActive {
			return devs[i].IsActive
		}
		return devs[i].Name < devs[j].Name
	})

	p.state.connectDevices = devs

	// only emit when the meaningful shape changes
	sig := connectDevicesSignature(devs)
	if sig == p.state.connectDevSig {
		return
	}
	p.state.connectDevSig = sig
	p.app.server.Emit(&ApiEvent{Type: ApiEventTypeConnectDevices, Data: devs})
}

// refreshKnownConnectDevices fetches the account-wide Connect device list from
// GET /me/player/devices and republishes the merged picker list. Failures keep
// the previous list (transient rate limits etc.). issue #127.
func (p *AppPlayer) refreshKnownConnectDevices(ctx context.Context) error {
	resp, err := p.sess.WebApi(ctx, http.MethodGet, "me/player/devices", nil, nil, nil)
	if err != nil {
		p.app.log.Warnf("connect devices: web api list fetch failed (keeping previous list): %v", err)
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		p.app.log.Warnf("connect devices: web api list returned status %d (keeping previous list)", resp.StatusCode)
		return fmt.Errorf("web api list returned status %d", resp.StatusCode)
	}
	var payload struct {
		Devices []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Type     string `json:"type"`
			IsActive bool   `json:"isActive"`
		} `json:"devices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		p.app.log.Warnf("connect devices: web api list decode failed (keeping previous list): %v", err)
		return err
	}
	known := make(map[string]knownConnectDevice, len(payload.Devices))
	for _, d := range payload.Devices {
		if d.ID == "" || d.ID == p.app.deviceId {
			continue
		}
		known[d.ID] = knownConnectDevice{name: d.Name, typ: webApiDeviceTypeName(d.Type), isActive: d.IsActive}
	}
	p.state.knownConnectDevices = known
	p.publishConnectDevices()
	return nil
}

// webApiDeviceTypeName maps the Web API's lowercase device types onto the
// Connect device type names used by the UI (see DeviceTypeIcon). WiiM Amp /
// Pro Plus register as AVR: they are streamer-amps each driving a speaker, so
// they render as speakers. issue #127.
func webApiDeviceTypeName(t string) string {
	switch strings.ToLower(t) {
	case "computer":
		return "COMPUTER"
	case "chromebook":
		return "CHROMEBOOK"
	case "smartphone":
		return "SMARTPHONE"
	case "tablet":
		return "TABLET"
	case "speaker":
		return "SPEAKER"
	case "tv":
		return "TV"
	case "avr":
		return "AVR"
	case "stb":
		return "STB"
	case "audiodongle", "audio_dongle":
		return "AUDIO_DONGLE"
	case "gameconsole", "game_console":
		return "GAME_CONSOLE"
	case "group":
		return deviceTypeGroup
	default:
		// keep unknown future types recognizable; the UI renders them as speakers
		return strings.ToUpper(t)
	}
}

func connectDevicesSignature(devs []ConnectDevice) string {
	var sb strings.Builder
	for _, d := range devs {
		fmt.Fprintf(&sb, "%s:%s:%t:%t;", d.Id, d.Name, d.IsActive, d.IsOffline)
	}
	return sb.String()
}

// returns the device snapshot, never nil
func (p *AppPlayer) connectDevicesOrEmpty() []ConnectDevice {
	if p.state.connectDevices == nil {
		return []ConnectDevice{}
	}
	return p.state.connectDevices
}

// drops the observed remote state when no device is active
func (p *AppPlayer) clearActiveDevice() {
	if p.state.remoteState == nil {
		return
	}
	p.state.remoteState = nil
	if v := p.app.voice; v != nil {
		v.notifyPlayback(false)
	}
	p.app.server.Emit(&ApiEvent{Type: ApiEventTypeObserverInactive})
}

// resolveTrackMetadata tries spclient first (fast), falls back to the web API
// when spclient is unavailable
func (p *AppPlayer) resolveTrackMetadata(ctx context.Context, spotId librespot.SpotifyId) resolvedTrackMeta {
	meta := p.resolveViaSpclient(ctx, spotId)
	if meta.artist != "" {
		return meta
	}

	if wb := p.resolveViaWebApi(ctx, spotId); wb.artist != "" {
		return wb
	}
	return meta
}

// fetches metadata for the current track off the run loop
func (p *AppPlayer) resolveCurrentTrackMetaAsync(uri string, spotId librespot.SpotifyId) {
	if p.metaResolveInFlight == uri || p.metaResolveFailedUri == uri {
		return
	}
	p.metaResolveInFlight = uri
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var meta resolvedTrackMeta
		if strings.HasPrefix(uri, "spotify:episode:") {
			// podcasts dont carry an artist name
			meta = p.resolveEpisodeMetadata(ctx, spotId)
		} else {
			meta = p.resolveTrackMetadata(ctx, spotId)
		}
		meta.uri = uri
		select {
		case p.metaResolvedCh <- meta:
		default:
			// drop
		}
	}()
}

// picks the closest cover file id and turns it into an image CDN url
func coverImageUrl(images []*metadatapb.Image, size string) string {
	fileId := getBestImageIdForSize(images, size)
	if fileId == nil {
		return ""
	}
	return "https://i.scdn.co/image/" + hex.EncodeToString(fileId)
}

// resolveEpisodeMetadata resolves a podcast episode's show name
func (p *AppPlayer) resolveEpisodeMetadata(ctx context.Context, spotId librespot.SpotifyId) resolvedTrackMeta {
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var ep metadatapb.Episode
	if err := p.sess.Spclient().ExtendedMetadataSimple(reqCtx, spotId,
		extmetadatapb.ExtensionKind_EPISODE_V4, &ep); err != nil {
		p.app.log.Debugf("observer: spclient episode metadata for %s failed: %v", spotId.Uri(), err)
		return resolvedTrackMeta{}
	}

	var meta resolvedTrackMeta
	meta.name = ep.GetName()
	if ep.Show != nil && ep.Show.Name != nil {
		meta.artist = *ep.Show.Name
		meta.album = *ep.Show.Name
	}
	if ep.CoverImage != nil {
		meta.imageUrl = coverImageUrl(ep.CoverImage.Image, p.app.cfg.ImageSize)
	}
	p.app.log.Debugf("observer: spclient episode metadata for %s: show=%q", spotId.Uri(), meta.artist)
	return meta
}

func (p *AppPlayer) resolveViaSpclient(ctx context.Context, spotId librespot.SpotifyId) resolvedTrackMeta {
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var trackMeta metadatapb.Track
	if err := p.sess.Spclient().ExtendedMetadataSimple(reqCtx, spotId,
		extmetadatapb.ExtensionKind_TRACK_V4, &trackMeta); err != nil {
		p.app.log.Debugf("observer: spclient metadata for %s failed: %v", spotId.Uri(), err)
		return resolvedTrackMeta{}
	}

	var meta resolvedTrackMeta
	if trackMeta.Name != nil {
		meta.name = *trackMeta.Name
	}
	if len(trackMeta.Artist) > 0 && trackMeta.Artist[0].Name != nil {
		meta.artist = *trackMeta.Artist[0].Name
	}
	if trackMeta.Album != nil {
		if trackMeta.Album.Name != nil {
			meta.album = *trackMeta.Album.Name
		}
		meta.imageUrl = coverImageUrl(trackMeta.Album.Cover, p.app.cfg.ImageSize)
		if meta.imageUrl == "" && trackMeta.Album.CoverGroup != nil {
			meta.imageUrl = coverImageUrl(trackMeta.Album.CoverGroup.Image, p.app.cfg.ImageSize)
		}
	}

	p.app.log.Debugf("observer: spclient metadata for %s: name=%q artist=%q, album=%q",
		spotId.Uri(), meta.name, meta.artist, meta.album)
	return meta
}

func (p *AppPlayer) resolveViaWebApi(ctx context.Context, spotId librespot.SpotifyId) resolvedTrackMeta {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	resp, err := p.sess.WebApi(reqCtx, "GET", "/v1/tracks/"+spotId.Base62(), nil, nil, nil)
	if err != nil {
		p.app.log.Debugf("observer: web api metadata for %s failed: %v", spotId.Uri(), err)
		return resolvedTrackMeta{}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		p.app.log.Debugf("observer: web api metadata for %s returned status %d", spotId.Uri(), resp.StatusCode)
		return resolvedTrackMeta{}
	}

	var data struct {
		Name    string `json:"name"`
		Artists []struct {
			Name string `json:"name"`
		} `json:"artists"`
		Album struct {
			Name   string `json:"name"`
			Images []struct {
				Url string `json:"url"`
			} `json:"images"`
		} `json:"album"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		p.app.log.Debugf("observer: web api metadata for %s decode failed: %v", spotId.Uri(), err)
		return resolvedTrackMeta{}
	}

	var meta resolvedTrackMeta
	meta.name = data.Name
	if len(data.Artists) > 0 {
		meta.artist = data.Artists[0].Name
	}
	meta.album = data.Album.Name
	if len(data.Album.Images) > 0 {
		meta.imageUrl = data.Album.Images[0].Url
	}

	p.app.log.Debugf("observer: web api metadata for %s: name=%q artist=%q, album=%q",
		spotId.Uri(), meta.name, meta.artist, meta.album)
	return meta
}

// issue #50: the queue backfill only needs the album cover, not full track
// metadata — this is the webArt hook handed to the queueResolver. It reuses
// resolveViaWebApi (the same /v1/tracks path the active track falls back
// to), so no new endpoint or token handling is involved. A uri that does not
// parse as a track id yields no cover, same as a web api failure: empty stays
// empty, no error propagation into the background pass.
func (p *AppPlayer) queueWebArt(ctx context.Context, uri string) string {
	spotId, err := librespot.SpotifyIdFromUri(uri)
	if err != nil || spotId == nil {
		return ""
	}
	return p.resolveViaWebApi(ctx, *spotId).imageUrl
}

const (
	pfAddToLibraryHash         = "7c5a69420e2bfae3da5cc4e14cbc8bb3f6090f80afc00ffc179177f19be3f33d"
	pfApplyCurationsHash       = "05b739a3a73091c213385233b9d3ed8a857c2ca29d2eebadb3d04ed12e288697"
	pfAreEntitiesInLibraryHash = "134337999233cc6fdd6b1e6dbf94841409f04a946c5c7b744b09ba0dfe5a85ed"
	// play history of the current user (web player "Recents" list)
	pfRecentsHash = "698be5892a3cc95331deebeff463d05dfdd5febf5254bea30b895b5a93dfb584"
)

// issue #15: the web client's child-entities op. Called with the pseudo uri
// spotify:collection:tracks it answers with the collection's concrete child
// entities — for Liked Songs that is the real per-user playlist carrying a
// spotify:playlist:<id>. Operation name + sha256 captured from the user's
// web-client DevTools session on 2026-09-21 (operationName
// "lookupChildEntities", variables {"uris": ["<playlist uri>"]}).
//
// As of 2026-10 this op is ABSENT from Spotify's current web-player build
// (swept the main bundle + all route chunks — zero hits), so on a fresh
// install the probe cannot resolve a playlist uri and its hash cannot be
// re-scraped from any live page. It stays as the last known discovery path:
// if Spotify ships a replacement lookup (or restores this op) the probe works
// again without a daemon change; until then the play path degrades to the
// standalone + queue-backfill fallback (issue #84), and every unresolved tap
// re-arms the resolver that runs it.
//
// Hardcoded on purpose, like pfRecentsHash: this op is deliberately NOT in
// opHashDefaults. Adding it there would make rotateOnce's haveAllTargets gate
// reject an entire freshly scraped table whenever the op is absent from the
// fetched chunks — blocking hash rotation of every other tracked op — and the
// stale on-disk pathfinder_hashes.json fixture would flip hasAllTargets() to
// false, forcing a startup scrape on every boot. If Spotify rotates this one
// hash, pathfinderQueryEx surfaces PersistedQueryNotFound, onPersistedDrift
// fires the existing re-scrape machinery for the ops that ARE tracked, and
// this probe simply degrades to a logged failure until the capture is
// refreshed by a firmware build.
const (
	pfLookupChildEntitiesOp   = "lookupChildEntities"
	pfLookupChildEntitiesHash = "91ce02e32b19123de231dc8de91fe4b9ab84eca087d4c015549308d77fbb6d10"
)

// returns the current hash for an operation
func (p *AppPlayer) hashOf(op string) string {
	return p.app.hashes.hash(op)
}

// fires re-scrape when a pathfinder call reports a rotated hash
func (p *AppPlayer) onPersistedDrift() {
	if v := p.app.voice; v != nil {
		v.triggerHashRotate()
	}
}

// reports whether a graphQL error signals a rotated hash
func isPersistedQueryErr(e error) bool {
	s := e.Error()
	return strings.Contains(s, "PersistedQueryNotFound") || strings.Contains(s, "PersistedQueryNotSupported")
}

func pathfinderGraphQLError(body []byte) error {
	var r struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &r) == nil && len(r.Errors) > 0 {
		return fmt.Errorf("pathfinder: %s", r.Errors[0].Message)
	}
	return nil
}

func (p *AppPlayer) pathfinderQuery(ctx context.Context, body []byte) ([]byte, error) {
	resp, err := p.sess.PartnerApi(ctx, body)
	if err != nil {
		return nil, fmt.Errorf("pathfinder request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, _ := io.ReadAll(resp.Body)

	// Log the failure body
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := string(data)
		if len(snippet) > 500 {
			snippet = snippet[:500]
		}
		p.app.log.Warnf("pathfinder: status=%d ct=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), snippet)
	}

	switch resp.StatusCode {
	case 401, 403:
		return nil, ErrForbidden
	case 429:
		return nil, ErrTooManyRequests
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("pathfinder returned status %d", resp.StatusCode)
	}

	if e := pathfinderGraphQLError(data); e != nil {
		if isPersistedQueryErr(e) {
			p.onPersistedDrift()
		}
		return nil, e
	}
	return data, nil
}

type pathfinderError struct {
	Status         int
	RetryAfter     time.Duration
	PersistedQuery bool
	msg            string
}

func (e *pathfinderError) Error() string { return e.msg }

// for the catalog sync
func (p *AppPlayer) pathfinderQueryEx(ctx context.Context, body []byte, force bool) ([]byte, error) {
	resp, err := p.sess.PartnerApiEx(ctx, body, force)
	if err != nil {
		return nil, fmt.Errorf("pathfinder request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, _ := io.ReadAll(resp.Body)
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := string(data)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return nil, &pathfinderError{
			Status:     resp.StatusCode,
			RetryAfter: retryAfter,
			msg:        fmt.Sprintf("pathfinder status %d: %s", resp.StatusCode, snippet),
		}
	}

	if msg := pathfinderGraphQLErrorMsg(data); msg != "" {
		pq := strings.Contains(msg, "PersistedQueryNotFound") || strings.Contains(msg, "PersistedQueryNotSupported")
		return nil, &pathfinderError{Status: 200, PersistedQuery: pq, msg: "pathfinder: " + msg}
	}
	return data, nil
}

func pathfinderGraphQLErrorMsg(body []byte) string {
	var r struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &r) == nil && len(r.Errors) > 0 {
		return r.Errors[0].Message
	}
	return ""
}

func parseRetryAfter(h string) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	if secs, err := strconv.Atoi(h); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

// report whether the URI is in liked songs
func (p *AppPlayer) checkTrackSaved(ctx context.Context, uri string) (bool, error) {
	if !strings.HasPrefix(uri, "spotify:") {
		return false, ErrBadRequest
	}

	body, _ := json.Marshal(map[string]any{
		"operationName": "areEntitiesInLibrary",
		"variables":     map[string]any{"uris": []string{uri}},
		"extensions": map[string]any{
			"persistedQuery": map[string]any{"version": 1, "sha256Hash": p.hashOf("areEntitiesInLibrary")},
		},
	})

	data, err := p.pathfinderQuery(ctx, body)
	if err != nil {
		return false, err
	}

	var r struct {
		Data struct {
			Lookup []struct {
				Saved *bool `json:"saved"`
				Data  struct {
					Saved *bool `json:"saved"`
				} `json:"data"`
			} `json:"lookup"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &r) == nil && len(r.Data.Lookup) > 0 {
		e := r.Data.Lookup[0]
		if e.Data.Saved != nil {
			return *e.Data.Saved, nil
		}
		if e.Saved != nil {
			return *e.Saved, nil
		}
	}
	return false, nil
}

// adds or removes the track or local file from liked songs
func (p *AppPlayer) setTrackSaved(ctx context.Context, uri string, saved bool) error {
	if !strings.HasPrefix(uri, "spotify:") {
		return ErrBadRequest
	}

	var body []byte
	switch {
	case saved && strings.HasPrefix(uri, "spotify:local:"):
		body = p.applyCurationsBody(uri, "CURATE")
	case saved:
		body, _ = json.Marshal(map[string]any{
			"operationName": "addToLibrary",
			"variables":     map[string]any{"libraryItemUris": []string{uri}},
			"extensions": map[string]any{
				"persistedQuery": map[string]any{"version": 1, "sha256Hash": p.hashOf("addToLibrary")},
			},
		})
	default:
		body = p.applyCurationsBody(uri, "UNCURATE")
	}

	if _, err := p.pathfinderQuery(ctx, body); err != nil {
		return err
	}
	p.app.log.Infof("liked songs: %s %s", map[bool]string{true: "added", false: "removed"}[saved], uri)
	return nil
}

func (p *AppPlayer) applyCurationsBody(uri, curationType string) []byte {
	body, _ := json.Marshal(map[string]any{
		"operationName": "applyCurations",
		"variables": map[string]any{
			"input": map[string]any{
				"curations": []any{
					map[string]any{"contextUri": "spotify:collection:tracks", "curationType": curationType},
				},
				"itemUris": []string{uri},
			},
		},
		"extensions": map[string]any{
			"persistedQuery": map[string]any{"version": 1, "sha256Hash": p.hashOf("applyCurations")},
		},
	})
	return body
}

// reports whether the active Spotify device is the kind we might be bonded to over Bluetooth
// spotify reports a tablet as TABLET rather than SMARTPHONE
func canRoutePhoneVolume(deviceType string) bool {
	switch deviceType {
	case "SMARTPHONE", "TABLET":
		return true
	default:
		return false
	}
}

// trackIdFromTrackURI extracts the track id a /observer/status response uses
// for track_id + lyrics_url from a remote-state track URI (issue #47):
//   - legacy Spotify Connect form: three colon-separated parts, any scheme -
//     the third part is the id (behavior unchanged);
//   - Music Assistant media URIs look like "<provider>[-<instance>]://track/<id>"
//     (e.g. "spotify--yofvZfhZ://track/4ml1Eq4wmcdfN0Q6pNEly7"): only the
//     "track" domain yields an id, everything else (episodes, local files,
//     streams) stays "" - their lyrics are out of scope.
func trackIdFromTrackURI(uri string) string {
	if parts := strings.SplitN(uri, ":", 3); len(parts) == 3 {
		return parts[2]
	}
	if i := strings.Index(uri, "://"); i >= 0 {
		rest := uri[i+len("://"):]
		if j := strings.Index(rest, "/"); j > 0 && rest[:j] == "track" {
			return rest[j+1:]
		}
	}
	return ""
}

func (p *AppPlayer) handleApiRequest(ctx context.Context, req ApiRequest) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	switch req.Type {
	case ApiRequestTypeRoot:
		return &ApiResponseRoot{PlaybackReady: p.playbackReady()}, nil

	case ApiRequestTypeWebApi:
		data := req.Data.(ApiRequestDataWebApi)
		p.app.log.Debugf("web-api: %s %s", data.Method, data.Path)
		resp, err := p.sess.WebApi(ctx, data.Method, data.Path, data.Query, nil, nil)
		if err != nil {
			p.app.log.Errorf("web-api: %s %s failed: %v", data.Method, data.Path, err)
			return nil, fmt.Errorf("failed to send web api request: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()

		switch resp.StatusCode {
		case 400:
			return nil, ErrBadRequest
		case 403:
			return nil, ErrForbidden
		case 404:
			return nil, ErrNotFound
		case 405:
			return nil, ErrMethodNotAllowed
		case 429:
			return nil, ErrTooManyRequests
		}

		if !strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
			respBody, err := io.ReadAll(resp.Body)
			if err != nil {
				return nil, fmt.Errorf("failed to read response body: %w", err)
			}
			p.app.log.Debugf("web-api: %s %s returned non-JSON (%d bytes)", data.Method, data.Path, len(respBody))
			return respBody, nil
		}

		var respJson any
		if err = json.NewDecoder(resp.Body).Decode(&respJson); err != nil {
			p.app.log.Errorf("web-api: %s %s decode error: %v", data.Method, data.Path, err)
			return nil, fmt.Errorf("failed to decode response body: %w", err)
		}
		p.app.log.Debugf("web-api: %s %s success (status %d)", data.Method, data.Path, resp.StatusCode)
		return respJson, nil

	case ApiRequestTypeWebApiLocal:
		data := req.Data.(ApiRequestDataWebApi)
		p.app.log.Debugf("web-api (local): %s %s", data.Method, data.Path)
		return p.handleWebApiLocal(ctx, data)

	case ApiRequestTypeStatus:
		resp := &ApiResponseStatus{
			Username:   p.sess.Username(),
			DeviceId:   p.app.deviceId,
			DeviceType: p.app.deviceType.String(),
			DeviceName: p.app.cfg.DeviceName,
			Stopped:    true,
			Paused:     false,
		}
		return resp, nil

	case ApiRequestTypeToken:
		accessToken, err := p.sess.Spclient().GetAccessToken(ctx, true)
		if err != nil {
			return nil, fmt.Errorf("failed getting access token: %w", err)
		}
		return &ApiResponseToken{Token: accessToken}, nil

	case ApiRequestTypeObserverStatus:
		settingUp := false
		var setupProgress *catalogProgress
		if v := p.app.voice; v != nil && v.firstSyncInProgress.Load() {
			settingUp = true
			setupProgress = v.syncProgressSnapshot()
		}
		if p.state.remoteState == nil {
			message := "no remote device is currently playing"
			if settingUp {
				message = "setting things up"
			}
			resp := map[string]any{
				"active":            false,
				"message":           message,
				"setting_up":        settingUp,
				"devices":           p.connectDevicesOrEmpty(),
				"utc_offset_min":    p.app.utcOffsetMin(),
				"latest_version":    p.app.latestVersion(),
				"latest_highlights": p.app.latestHighlights(),
				"update_available":  p.app.updateAvailable(),
				"update_mandatory":  p.app.updateMandatory(),
			}
			if setupProgress != nil {
				resp["setting_up_progress"] = setupProgress
			}
			return resp, nil
		}

		rs := p.state.remoteState
		trackId := trackIdFromTrackURI(rs.TrackUri)
		lyricsUrl := ""
		if trackId != "" {
			lyricsUrl = fmt.Sprintf("/lyrics/%s", trackId)
		}

		resp := map[string]any{
			"active":            true,
			"device_id":         rs.DeviceId,
			"device_name":       rs.DeviceName,
			"device_type":       rs.DeviceType,
			"track_id":          trackId,
			"track_uri":         rs.TrackUri,
			"track_name":        rs.TrackName,
			"track_artist":      rs.TrackArtist,
			"track_album":       rs.TrackAlbum,
			"track_image":       rs.TrackImageUrl,
			"context_uri":       rs.ContextUri,
			"context_name":      rs.ContextName,
			"duration":          rs.Duration,
			"position":          rs.RemotePosition(),
			"is_playing":        rs.IsPlaying,
			"is_paused":         rs.IsPaused,
			"volume":            rs.Volume,
			"volume_max":        MaxStateVolume,
			"volume_disabled":   rs.VolumeDisabled,
			"volume_steps":      rs.VolumeSteps,
			"shuffle":           rs.ShuffleContext,
			"smart_shuffle":     rs.SmartShuffle,
			"repeat_context":    rs.RepeatContext,
			"repeat_track":      rs.RepeatTrack,
			"disallow_prev":     rs.DisallowSkipPrev,
			"disallow_next":     rs.DisallowSkipNext,
			"disallow_seek":     rs.DisallowSeek,
			"prev_tracks":       rs.PrevTracks,
			"next_tracks":       rs.NextTracks,
			"lyrics_url":        lyricsUrl,
			"raw_metadata":      rs.RawMetadata,
			"setting_up":        settingUp,
			"devices":           p.connectDevicesOrEmpty(),
			"utc_offset_min":    p.app.utcOffsetMin(),
			"latest_version":    p.app.latestVersion(),
			"latest_highlights": p.app.latestHighlights(),
			"update_available":  p.app.updateAvailable(),
			"update_mandatory":  p.app.updateMandatory(),
		}
		if setupProgress != nil {
			resp["setting_up_progress"] = setupProgress
		}
		return resp, nil

	case ApiRequestTypeConnectDevices:
		return map[string]any{"devices": p.connectDevicesOrEmpty()}, nil

	case ApiRequestTypeConnectRefresh:
		// on-demand refresh for the UI (Idle Screen mount); failures keep the
		// previous list and surface as an error status
		if err := p.refreshKnownConnectDevices(ctx); err != nil {
			return nil, err
		}
		return map[string]any{"devices": p.connectDevicesOrEmpty()}, nil

	case ApiRequestTypeTransfer:
		data, _ := req.Data.(ApiRequestDataTransfer)
		return nil, p.sendTransfer(ctx, data.DeviceId)

	case ApiRequestTypeMaDevices:
		// issue #134: Music Assistant device list (pinned contract shape)
		return p.maListDevices(ctx)

	case ApiRequestTypeMaPlayerSelect:
		data, _ := req.Data.(ApiRequestDataMaPlayerSelect)
		return p.maSelectPlayer(ctx, data.PlayerID)

	case ApiRequestTypeMaPlaylists:
		// issue #138: MA content menus (pinned contract shapes)
		return p.maListPlaylists(ctx)

	case ApiRequestTypeMaPlaylistItems:
		data, _ := req.Data.(ApiRequestDataMaPlaylistItems)
		return p.maListPlaylistItems(ctx, data.ItemID)

	case ApiRequestTypeMaRecent:
		limit, _ := req.Data.(int)
		return p.maListRecent(ctx, limit)

	case ApiRequestTypeResume:
		// issue #134: MA backend owns playback controls while active
		if p.maModeActive() {
			return nil, p.maSend(ctx, "resume", nil)
		}

		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for resume")
		}
		return nil, p.sendDeviceCommand(ctx, targetId, targetName, connectCommand{Endpoint: "resume"})
	case ApiRequestTypeResumeLast:
		// issue #134: resume_last maps to MA's Play (resume semantics)
		if p.maModeActive() {
			return nil, p.maSend(ctx, "play", nil)
		}

		p.transferIfNeeded(ctx)
		return nil, p.resumeLastDevice(ctx)
	case ApiRequestTypePause:
		if p.maModeActive() {
			return nil, p.maSend(ctx, "pause", nil)
		}

		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for pause")
		}
		return nil, p.sendDeviceCommand(ctx, targetId, targetName, connectCommand{Endpoint: "pause"})
	case ApiRequestTypePlayPause:
		if p.maModeActive() {
			return nil, p.maSend(ctx, "playpause", nil)
		}

		// pick the endpoint from the last known playback state
		endpoint := "resume"
		if rs := p.state.remoteState; rs != nil && rs.IsPlaying && !rs.IsPaused {
			endpoint = "pause"
		}
		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for playpause")
		}
		return nil, p.sendDeviceCommand(ctx, targetId, targetName, connectCommand{Endpoint: endpoint})
	case ApiRequestTypeNext:
		if p.maModeActive() {
			return nil, p.maSend(ctx, "next", nil)
		}

		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for next")
		}
		return nil, p.sendDeviceCommand(ctx, targetId, targetName, connectCommand{Endpoint: "skip_next"})
	case ApiRequestTypePrev:
		if p.maModeActive() {
			return nil, p.maSend(ctx, "prev", nil)
		}

		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for prev")
		}
		return nil, p.sendDeviceCommand(ctx, targetId, targetName, connectCommand{Endpoint: "skip_prev"})
	case ApiRequestTypeSeek:
		if p.maModeActive() {
			d, _ := req.Data.(ApiRequestDataSeek)
			return nil, p.maSend(ctx, "seek", d)
		}

		data, _ := req.Data.(ApiRequestDataSeek)
		if data.Relative {
			return nil, fmt.Errorf("relative seek not supported in observer mode")
		}
		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for seek")
		}
		return nil, p.sendDeviceCommand(ctx, targetId, targetName, connectCommand{Endpoint: "seek_to", Value: data.Position})
	case ApiRequestTypeSetShufflingContext:
		if p.maModeActive() {
			d, _ := req.Data.(ApiRequestDataShuffle)
			return nil, p.maSend(ctx, "shuffle", d)
		}

		data, _ := req.Data.(ApiRequestDataShuffle)
		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for shuffle")
		}
		return nil, p.sendDeviceCommand(ctx, targetId, targetName, buildShuffleCommand(data))
	case ApiRequestTypeSetRepeatingContext:
		if p.maModeActive() {
			v, _ := req.Data.(bool)
			return nil, p.maSend(ctx, "repeat_context", v)
		}

		val, _ := req.Data.(bool)
		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for repeat context")
		}
		return nil, p.sendDeviceCommand(ctx, targetId, targetName, connectCommand{Endpoint: "set_repeating_context", Value: val})
	case ApiRequestTypeSetRepeatingTrack:
		if p.maModeActive() {
			v, _ := req.Data.(bool)
			return nil, p.maSend(ctx, "repeat_track", v)
		}

		val, _ := req.Data.(bool)
		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for repeat track")
		}
		return nil, p.sendDeviceCommand(ctx, targetId, targetName, connectCommand{Endpoint: "set_repeating_track", Value: val})

	case ApiRequestTypeDjSignal:
		// the receiving Spotify client acts on this and asks the backend for a new DJ set
		return nil, p.sendActiveDeviceCommand(ctx, connectCommand{Endpoint: "signal", SignalId: "jump"})

	case ApiRequestTypeGetVolume:
		rs := p.state.remoteState
		if rs == nil || rs.DeviceId == "" {
			return nil, fmt.Errorf("no active remote device known yet")
		}
		return &ApiResponseVolume{Value: rs.Volume, Max: MaxStateVolume}, nil

	case ApiRequestTypeSetVolume:
		if p.maModeActive() {
			d, _ := req.Data.(ApiRequestDataVolume)
			return nil, p.maSend(ctx, "volume", d)
		}

		data, _ := req.Data.(ApiRequestDataVolume)
		rs := p.state.remoteState
		if rs == nil || rs.DeviceId == "" {
			return nil, fmt.Errorf("no active remote device known yet")
		}
		if rs.VolumeDisabled {
			// route volume controls to phone directly
			if data.Relative && canRoutePhoneVolume(rs.DeviceType) && p.app.bt != nil && p.app.bt.SendPhoneVolumeSteps(int(data.Volume)) {
				p.app.log.Debugf("set_volume: routed %+d phone-volume step(s) (%s)", data.Volume, rs.DeviceName)
				return nil, nil
			}
			return nil, fmt.Errorf("active device does not allow volume control")
		}
		target := int64(data.Volume)
		if data.Relative {
			target = int64(rs.Volume) + int64(data.Volume)
		}
		if target < 0 {
			target = 0
		}
		if target > MaxStateVolume {
			target = MaxStateVolume
		}
		// TEMP diagnostic logging while calibrating the volume knob.
		p.app.log.Infof("set_volume: req={vol:%d rel:%v} deviceVol:%d -> target:%d (%s)",
			data.Volume, data.Relative, rs.Volume, target, rs.DeviceName)
		return nil, p.sendActiveDeviceVolume(ctx, target)

	case ApiRequestTypePlay:
		// issue #138: MA backend owns /player/play while active - the UI sends
		// tapped items (with optional offset) from its track lists, and maSend
		// maps them onto the MA queue commands instead of a Connect device.
		if p.maModeActive() {
			d, _ := req.Data.(ApiRequestDataPlay)
			return nil, p.maSend(ctx, "play", d)
		}
		// tell the target device to start a context. issue #56: liked songs
		// play through the REAL per-user playlist uri (spotify:playlist:<id>,
		// resolved in the background and persisted) — the bare pseudo id AND
		// the user-specific collection form before it are both rejected by
		// Connect receivers and clear playback, so neither is ever sent. Until
		// a real uri has resolved, a liked-songs tap falls back to standalone
		// track playback (the tapped track, or the first library track) and —
		// issue #84 — queues the REST of the collection into the target's
		// queue in the background, so the whole liked list plays.
		data, _ := req.Data.(ApiRequestDataPlay)
		if data.Uri == "" {
			return nil, fmt.Errorf("play requires a context uri")
		}
		p.transferIfNeeded(ctx)
		targetId, targetName, _ := p.resolveTargetDevice()
		if targetId == "" {
			return nil, fmt.Errorf("no target device for play")
		}
		isLiked := data.Uri == likedCollectionUri
		sendData := data
		if isLiked {
			resolved := p.cachedLikedPlaylistURI()
			if resolved == "" {
				// the real context is not available yet — never send the
				// pseudo/user-form collection contexts (the receiver rejects
				// them), play the tapped track standalone instead. Re-arm
				// the background resolver on the way: a run that exhausted
				// its budget has already exited (the single-flight guard
				// resets on EVERY exit, budget exhaustion included), so the
				// tap restarts discovery — healing the dead state if Spotify
				// ships a working lookup again, and keeping the dealer-push
				// / me/playlists opportunistic paths warm. The CAS inside
				// makes duplicate re-arms no-ops.
				if stop := p.app.likedPlaylistStopCh; stop != nil {
					go p.resolveLikedPlaylistURIInBackground(stop)
				}
				return nil, p.playLikedSongsFallback(ctx, targetId, targetName, data)
			}
			sendData.Uri = resolved
		}
		cmd := buildPlayCommand(sendData)
		shuf := "inherit"
		if data.Shuffle != nil {
			shuf = fmt.Sprintf("%v", *data.Shuffle)
		}
		// TEMP diagnostic logging while verifying the play envelope on hardware.
		offsetStr := ""
		if data.Offset != nil {
			offsetStr = fmt.Sprintf(" offset={uri:%q pos:%d}", data.Offset.Uri, data.Offset.Position)
		}
		reqStr := ""
		if isLiked {
			reqStr = fmt.Sprintf(" (requested %s)", likedCollectionUri)
		}
		p.app.log.Infof("play: context=%s%s skipTo=%q shuffle=%s%s -> %s", sendData.Uri, reqStr, data.SkipToUri, shuf, offsetStr, targetName)
		if err := p.sendDeviceCommand(ctx, targetId, targetName, cmd); err != nil {
			return nil, err
		}
		// issue #56: the liked-session flag (queue expansion pages library
		// tracks even for a playlist-shaped Connect echo) describes the
		// current session only — every new play supersedes it.
		p.likedSessionActive.Store(isLiked)
		return nil, nil

	case ApiRequestTypeSearch:
		data, _ := req.Data.(ApiRequestDataSearch)
		if data.TopN {
			return p.searchTracks(ctx, data.Query)
		}
		return p.searchTrack(ctx, data.Query)

	case ApiRequestTypeCatalogPage:
		data, _ := req.Data.(ApiRequestDataCatalogPage)
		return p.catalogPage(ctx, data)

	case ApiRequestTypeLibraryPlaylists:
		data, _ := req.Data.(ApiRequestDataLibraryPage)
		return p.libraryPlaylists(ctx, data)

	case ApiRequestTypeLibraryPlaylist:
		data, _ := req.Data.(ApiRequestDataLibraryPage)
		return p.libraryPlaylist(ctx, data)

	case ApiRequestTypeAddToQueue:
		uri, _ := req.Data.(string)
		if uri == "" {
			return nil, fmt.Errorf("add_to_queue requires a uri")
		}
		return nil, p.sendActiveDeviceCommand(ctx, connectCommand{
			Endpoint: "add_to_queue",
			Track: &connectQueueTrack{
				Uri:      uri,
				Provider: "queue",
				Metadata: map[string]string{"is_queued": "true"},
			},
		})

	case ApiRequestTypeGetSaved:
		data, _ := req.Data.(ApiRequestDataSaved)
		if p.maModeActive() {
			// MA mode: favorites live in MA's library, resolved per uri;
			// lookup failures degrade to "not saved" inside - the toggle
			// must never 400 on MA track URIs (the spotify: prefix gate
			// below did).
			return map[string]any{"saved": p.maCheckTrackSaved(ctx, data.Uri)}, nil
		}
		saved, err := p.checkTrackSaved(ctx, data.Uri)
		if err != nil {
			return nil, err
		}
		return map[string]any{"saved": saved}, nil

	case ApiRequestTypeSetSaved:
		data, _ := req.Data.(ApiRequestDataSaved)
		if p.maModeActive() {
			if err := p.maSetTrackSaved(ctx, data.Uri, data.Saved); err != nil {
				return nil, err
			}
			return map[string]any{"saved": data.Saved}, nil
		}
		if err := p.setTrackSaved(ctx, data.Uri, data.Saved); err != nil {
			return nil, err
		}
		return map[string]any{"saved": data.Saved}, nil

	default:
		return nil, fmt.Errorf("unknown request type: %s", req.Type)
	}
}

// connectCommand is the JSON shape of a single Spotify Connect remote-control command
type connectCommand struct {
	Endpoint      string             `json:"endpoint"`
	SignalId      string             `json:"signal_id,omitempty"`
	Value         any                `json:"value,omitempty"`
	Context       *connectContext    `json:"context,omitempty"`
	Options       *connectOptions    `json:"options,omitempty"`
	PlayOrigin    *connectOrigin     `json:"play_origin,omitempty"`
	LoggingParams *connectLogging    `json:"logging_params,omitempty"`
	Track         *connectQueueTrack `json:"track,omitempty"`
	// set_options fields (issue #39, verified wire protocol): siblings of
	// "endpoint" inside the command object, cf. SetOptionsRequest proto
	// (shuffling_context=3, modes=7 map<string,string>).
	ShufflingContext *bool             `json:"shuffling_context,omitempty"`
	Modes            map[string]string `json:"modes,omitempty"`
}

type connectQueueTrack struct {
	Uri      string            `json:"uri"`
	Provider string            `json:"provider,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// connectContext/connectOptions/connectOrigin/connectLogging are the play-command sub-objects
type connectContext struct {
	Uri      string   `json:"uri"`
	Url      string   `json:"url,omitempty"`
	Metadata struct{} `json:"metadata"`
}

type connectOptions struct {
	License               string                       `json:"license,omitempty"`
	SkipTo                connectSkipTo                `json:"skip_to"`
	Offset                *connectOffset               `json:"offset,omitempty"`
	PlayerOptionsOverride connectPlayerOptionsOverride `json:"player_options_override"`
}

// connectOffset is the play command's start position inside the context
// (absolute index and/or the track uri to resolve within the context)
type connectOffset struct {
	Uri      string `json:"uri,omitempty"`
	Position int    `json:"position,omitempty"`
}

type connectPlayerOptionsOverride struct {
	ShufflingContext *bool `json:"shuffling_context,omitempty"`
}

type connectSkipTo struct {
	TrackUri string `json:"track_uri,omitempty"`
}

type connectOrigin struct {
	FeatureIdentifier  string `json:"feature_identifier"`
	FeatureVersion     string `json:"feature_version,omitempty"`
	ReferrerIdentifier string `json:"referrer_identifier,omitempty"`
}

type connectLogging struct {
	PageInstanceIds []string `json:"page_instance_ids"`
	InteractionIds  []string `json:"interaction_ids"`
	CommandId       string   `json:"command_id"`
}

// randomCommandId returns a 32-char hex id
func randomCommandId() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "00000000000000000000000000000000"
	}
	return hex.EncodeToString(b)
}

type connectCommandEnvelope struct {
	Command connectCommand `json:"command"`
}

// buildPlayCommand assembles the connect play command envelope for starting a
// context. Pure function of the request data so the wire contract stays
// unit-testable without a live cluster.
func buildPlayCommand(data ApiRequestDataPlay) connectCommand {
	cmd := connectCommand{
		Endpoint: "play",
		Context: &connectContext{
			Uri: data.Uri,
			Url: "context://" + data.Uri,
		},
		Options: &connectOptions{License: "tft"},
		PlayOrigin: &connectOrigin{
			FeatureIdentifier:  "your_library",
			FeatureVersion:     "go-librespot",
			ReferrerIdentifier: "your_library",
		},
		LoggingParams: &connectLogging{
			PageInstanceIds: []string{},
			InteractionIds:  []string{},
			CommandId:       randomCommandId(),
		},
	}
	if data.SkipToUri != "" {
		cmd.Options.SkipTo = connectSkipTo{TrackUri: data.SkipToUri}
	} else if data.Offset != nil && data.Offset.Uri != "" {
		// bug29: connect receivers (go-librespot, Spotify web player) ignore
		// `options.offset` and only honor `options.skip_to.track_uri` to start
		// a context at a given track. Mirror the offset's track uri into
		// skip_to so the playlist actually starts at the requested track.
		cmd.Options.SkipTo = connectSkipTo{TrackUri: data.Offset.Uri}
	}
	if data.Offset != nil {
		cmd.Options.Offset = &connectOffset{Uri: data.Offset.Uri, Position: data.Offset.Position}
	}
	if data.Shuffle != nil {
		cmd.Options.PlayerOptionsOverride.ShufflingContext = data.Shuffle
	}
	return cmd
}

// issue #56: the bare "Liked Songs" pseudo context id AND the user-specific
// `spotify:user:<id>:collection:tracks` form are both rejected by Connect
// receivers (proven on-device: playback is cleared). The only liked-songs
// context that reliably starts is the REAL per-user playlist uri
// (spotify:playlist:<id>), which lands in state.LikedPlaylistURI via the CI-
// baked config value (seedBakedLikedPlaylistURI), the dealer-push capture, or
// the background resolver. Until it resolves, a liked-songs tap uses the
// standalone-track fallback instead of sending an unusable context — and the
// play path's re-arm keeps the uri discovery alive meanwhile. Spotify's global
// "Today's Top Hits" playlist is NOT an account-scoped liked-songs context and
// must not be sent here.

// resolvePlayContextUri maps the bare liked-songs pseudo context to the
// persisted real per-user playlist uri before the play command envelope is
// built. Every other context passes through unchanged; the pseudo id without
// a resolved playlist uri comes back empty — callers must treat empty as
// "context unavailable" (sending it, or the bare pseudo id, would clear
// playback).
func (p *AppPlayer) resolvePlayContextUri(uri string) string {
	if uri != likedCollectionUri {
		return uri
	}
	return p.cachedLikedPlaylistURI()
}

// playLikedSongsFallback serves a liked-songs tap while the real per-user
// playlist uri has not resolved yet (issue #56): standalone playback of the
// tapped track when the offset carries one, otherwise of the first library
// track via a bounded fetch. It never sends the pseudo/user-form collection
// contexts and never marks the session as liked — it is a plain track play;
// the play path's re-arm keeps the real playlist-uri discovery alive until it
// resolves.
func (p *AppPlayer) playLikedSongsFallback(ctx context.Context, targetId, targetName string, data ApiRequestDataPlay) error {
	// the standalone fallback is a plain track play: the previous session's
	// liked flag does not carry over
	p.likedSessionActive.Store(false)

	trackUri := ""
	if data.Offset != nil {
		trackUri = data.Offset.Uri
	}
	if trackUri == "" {
		fetch := p.libraryFirstTrackFn
		if fetch == nil {
			fetch = func(c context.Context) (string, error) {
				items, _, err := p.libraryTracksPage(c, 0, 1, false)
				if err != nil {
					return "", err
				}
				if len(items) == 0 || items[0].Uri == "" {
					return "", fmt.Errorf("library has no tracks")
				}
				return items[0].Uri, nil
			}
		}
		boundedCtx, cancel := context.WithTimeout(ctx, likedFallbackFetchTimeout)
		defer cancel()
		fetched, err := fetch(boundedCtx)
		if err != nil {
			p.app.log.Warnf("play: liked-songs fallback could not resolve a first library track (%v)", err)
			return fmt.Errorf("liked songs are still being set up, please try again shortly")
		}
		trackUri = fetched
		p.app.log.Infof("play: liked-songs context unresolved, falling back to first library track %s", trackUri)
	} else {
		p.app.log.Infof("play: liked-songs context unresolved, falling back to standalone track %s", trackUri)
	}

	if trackUri == "" {
		// an empty offset uri or an empty fetch result would send a context
		// the receiver cannot honor — refuse like any other setup failure
		return fmt.Errorf("liked songs are still being set up, please try again shortly")
	}

	cmd := buildPlayCommand(ApiRequestDataPlay{Uri: trackUri, Shuffle: data.Shuffle})
	if err := p.sendDeviceCommand(ctx, targetId, targetName, cmd); err != nil {
		return fmt.Errorf("liked-songs fallback play failed: %w", err)
	}
	return nil
}

// seedBakedLikedPlaylistURI applies the CI-baked liked-songs playlist URI —
// Config.LikedPlaylistURI, injected into go-librespot-config.yml at firmware
// image-build time from the mira-firmware repo secret LIKED_PLAYLIST_URI (see
// config.yml: the same mechanism as the homeassistant token) — to the
// persisted state when the state carries none. issue #84: with a real per-user
// playlist uri in state, every liked-songs play goes out with a context
// Connect receivers accept from the very first tap, so no background
// resolution is needed while the baked value is present. A value resolved
// elsewhere (dealer push, me/playlists scan, an earlier boot) is never
// overwritten; an empty baked value leaves the resolver as the discovery path.
func (p *AppPlayer) seedBakedLikedPlaylistURI() {
	if p.cachedLikedPlaylistURI() != "" {
		return
	}
	if uri := p.app.cfg.LikedPlaylistURI; uri != "" {
		p.setLikedPlaylistURI(uri)
	}
}

// cachedLikedPlaylistURI returns the persisted real per-user liked-songs
// playlist uri or "" when it has not been resolved yet (fresh install, or
// state written before the real-playlist-context fix)
func (p *AppPlayer) cachedLikedPlaylistURI() string {
	p.app.state.Lock()
	uri := p.app.state.LikedPlaylistURI
	p.app.state.Unlock()
	return uri
}

// setLikedPlaylistURI caches + persists the resolved liked-songs playlist uri
// so every later play goes out with the real context directly. House pattern:
// mutate under the state lock, persist outside it (cf. onOAuthTokenChanged).
func (p *AppPlayer) setLikedPlaylistURI(uri string) {
	p.app.state.Lock()
	p.app.state.LikedPlaylistURI = uri
	p.app.state.Unlock()
	if err := p.app.persistState(); err != nil {
		p.app.log.Warnf("play: failed to persist the liked-songs playlist uri: %v", err)
	}
}

// resolveLikedPlaylistFromDealerPush opportunistically resolves the liked-songs
// playlist uri from an hm://playlist/ dealer push (issue #56/#15). The receiver
// sees a fully decoded payload — base64 and gzip already stripped by
// dealer/recv.go — plus the raw push URI. Candidate sources, merged in priority
// order: (1) the bare id of an hm://playlist/v2/playlist/<id> push uri — the
// push is ABOUT that playlist, (2) literal spotify:playlist:<id> tokens in the
// payload bytes — Spotify ships protobuf payloads that carry the token verbatim
// where the JSON item walk finds nothing (T20 device capture), (3) the JSON
// item walk (kept for plain-JSON payload shapes). The merged list is
// de-duplicated, and each candidate must pass BOTH the pathfinder count query
// (total > 0) AND playlistV2.format == "liked-songs" — a missing/unreadable
// format rejects it (fail closed), so pushes for OTHER playlists can never be
// persisted as the liked-songs uri; the first passing candidate is persisted
// via setLikedPlaylistURI. Only fills state.LikedPlaylistURI when it is still
// empty — a value resolved elsewhere (background resolver, me/playlists scan)
// is never overwritten. Returns "" when nothing resolves.
func (p *AppPlayer) resolveLikedPlaylistFromDealerPush(ctx context.Context, msg dealer.Message) string {
	if p.cachedLikedPlaylistURI() != "" {
		return "" // already resolved; never overwrite
	}

	candidates := make([]string, 0, 4)
	if id := playlistIDFromDealerPushURI(msg.Uri); id != "" {
		candidates = append(candidates, "spotify:playlist:"+id) // the push is ABOUT this playlist
	}
	for _, u := range playlistURIsInText(string(msg.Payload)) { // protobuf payloads carry literal tokens
		candidates = append(candidates, u)
	}
	if u := firstPlaylistURInItem(msg.Payload); u != "" {
		candidates = append(candidates, u)
	}

	seen := make(map[string]struct{}, len(candidates))
	out := candidates[:0]
	for _, c := range candidates {
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	if len(out) == 0 {
		p.app.log.Debugf("play: dealer-push liked-playlist scan found no spotify:playlist tokens (uri=%s)", msg.Uri)
		return ""
	}

	for _, cand := range out {
		total, ok, format, fok := p.validateLikedCandidate(ctx, cand)
		if !ok || total <= 0 {
			p.app.log.Debugf("play: dealer-push liked-playlist candidate %s failed validation (total=%d ok=%v)", cand, total, ok)
			continue
		}
		if !fok || format != likedSongsPlaylistFormat {
			p.app.log.Debugf("play: dealer candidate rejected (no liked-songs format): %s", cand)
			continue
		}
		p.setLikedPlaylistURI(cand)
		return cand
	}
	return ""
}

// likedSongsPlaylistFormat is the playlistV2.format value of the per-user
// liked-songs playlist in fetchPlaylist responses (issue #15 discriminator).
const likedSongsPlaylistFormat = "liked-songs"

// playlistIDFromDealerPushURI extracts the bare playlist id from an
// hm://playlist/v2/playlist/<id> push uri, where <id> matches
// ^[0-9A-Za-z]{20,25}$. ONLY that shape yields a uri-path candidate — other
// push shapes (hm://playlist/v2/list/..., artist lists, ...) must not produce
// one.
func playlistIDFromDealerPushURI(uri string) string {
	const prefix = "hm://playlist/v2/playlist/"
	if !strings.HasPrefix(uri, prefix) {
		return ""
	}
	id := uri[len(prefix):]
	if i := strings.IndexAny(id, "/?"); i >= 0 {
		id = id[:i]
	}
	if len(id) < 20 || len(id) > 25 {
		return ""
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return ""
		}
	}
	return id
}

// validateLikedCandidate runs the issue #15 acceptance check for one candidate
// liked-playlist uri: the pathfinder single-page fetch must yield total > 0
// AND playlistV2.format == "liked-songs". Both values come from ONE query via
// the shared meta cache (fetchPlaylistMeta). Returns the raw count and format
// results so the caller can log why a candidate was rejected; a missing format
// ("") never passes — fail closed. Tests swap the two fn seams; production
// uses the pathfinder-backed fetchers.
func (p *AppPlayer) validateLikedCandidate(ctx context.Context, cand string) (int, bool, string, bool) {
	countValidate := p.likedPlaylistCountFn
	if countValidate == nil {
		countValidate = p.fetchPlaylistCount
	}
	formatValidate := p.likedPlaylistFormatFn
	if formatValidate == nil {
		formatValidate = p.fetchPlaylistFormat
	}
	total, ok := countValidate(ctx, cand)
	if !ok || total <= 0 {
		return total, ok, "", false
	}
	format, fok := formatValidate(ctx, cand)
	return total, true, format, fok
}

// probeLookupChildEntities is the SECONDARY liked-playlist discovery step
// (issue #15). The current libraryV3 PseudoPlaylist payload carries no nested
// spotify:playlist uri, so instead of depending on its shape we issue the web
// client's own lookupChildEntities persisted query with the pseudo uri — the
// response body is token-scanned with playlistURIsInText and every candidate
// is validated in order with the count query (acceptance bar: total > 0); the
// first one that passes is persisted via setLikedPlaylistURI. Only runs while
// state.LikedPlaylistURI is still empty — a value resolved elsewhere (dealer
// push, an earlier attempt) is never re-validated or overwritten. All traffic
// goes through pathfinderQueryEx on the live session (never persisted tokens);
// a PersistedQuery error hands off to the existing re-scrape machinery and any
// failure yields "" so the caller's retry/backoff/budget semantics stay
// untouched (no new timers here).
func (p *AppPlayer) probeLookupChildEntities(ctx context.Context) string {
	if p.cachedLikedPlaylistURI() != "" {
		return "" // already resolved; never overwrite
	}

	body, err := json.Marshal(map[string]any{
		"operationName": pfLookupChildEntitiesOp,
		"variables":     map[string]any{"uris": []string{likedCollectionUri}},
		"extensions": map[string]any{
			"persistedQuery": map[string]any{"version": 1, "sha256Hash": pfLookupChildEntitiesHash},
		},
	})
	if err != nil {
		p.app.log.Warnf("play: liked-playlist child-entities probe marshal failed: %v", err)
		return ""
	}

	var data []byte
	if p.lookupChildEntitiesFn != nil {
		data, err = p.lookupChildEntitiesFn(ctx)
	} else {
		data, err = p.pathfinderQueryEx(ctx, body, false)
	}
	if err != nil {
		if pe, ok := err.(*pathfinderError); ok && pe.PersistedQuery {
			p.onPersistedDrift() // rotated hash → existing re-scrape machinery
		}
		p.app.log.Debugf("play: liked-playlist child-entities probe failed: %v", err)
		return ""
	}

	candidates := playlistURIsInText(string(data))
	if len(candidates) == 0 {
		p.app.log.Debugf("play: liked-playlist child-entities probe returned no spotify:playlist uris")
		return ""
	}

	validate := p.likedPlaylistCountFn
	if validate == nil {
		validate = p.fetchPlaylistCount
	}
	for _, cand := range candidates {
		if p.cachedLikedPlaylistURI() != "" {
			break // resolved in the meantime (dealer push or an earlier attempt)
		}
		total, ok := validate(ctx, cand)
		if !ok || total <= 0 {
			p.app.log.Debugf("play: liked-playlist child-entities candidate %s failed validation (total=%d ok=%v)", cand, total, ok)
			continue
		}
		p.setLikedPlaylistURI(cand)
		return cand
	}
	p.app.log.Debugf("play: liked-playlist child-entities probe found %d candidates but none passed validation", len(candidates))
	return ""
}

// issue #56 (real playlist context): pacing of the background liked-songs
// playlist-URI resolver — the same shape as the account-id resolver: one
// generous deadline per attempt, a retry delay that doubles per consecutive
// failure (30s start, 5min cap), and a wall-clock budget instead of an
// attempt count (chronic Spotify rate-limiting can outlast any fixed count).
const (
	likedPlaylistAttemptTimeout      = 20 * time.Second // > spclient's ~7s worst-case retry burst
	defaultLikedPlaylistBudget       = 24 * time.Hour   // wall-clock budget per resolver run
	defaultLikedPlaylistInitialDelay = 30 * time.Second // first retry delay, doubles per consecutive failure
	likedPlaylistMaxRetryDelay       = 5 * time.Minute  // cap on the doubling retry delay

	// likedFallbackFetchTimeout bounds the opportunistic first-library-track
	// fetch of the standalone-playback fallback — it must stay well inside the
	// UI's patience for a play tap even under Spotify rate limiting.
	likedFallbackFetchTimeout = 3 * time.Second
)

// resolveLikedPlaylistURIInBackground resolves the REAL per-user liked-songs
// playlist uri (spotify:playlist:<id>) so the play path can send a context
// Connect receivers actually accept (issue #56). Each attempt issues one
// libraryV3 pathfinder query — the same persisted query me/playlists serves —
// scans its Liked-Songs pseudo item for a nested playlist uri, and validates
// the candidate with one fetchPlaylist count query (a 200 with tracks is the
// acceptance bar). Failed attempts are retried until the uri is persisted:
// the retry delay doubles per consecutive failure (30s start, 5min cap)
// inside a wall-clock budget (default 24h). Single-flight: app start (Run),
// an OAuth re-pair (onOAuthTokenChanged) and the opportunistic me/playlists
// scan may all trigger it, but the guard lets only one loop run; it resets
// when the loop ends so a later trigger can start again. stop wakes the retry
// delay at shutdown / player teardown; the loop also exits on the first
// successful resolution and whenever the uri is already persisted.
func (p *AppPlayer) resolveLikedPlaylistURIInBackground(stop <-chan struct{}) {
	if !p.likedPlaylistURIRunning.CompareAndSwap(false, true) {
		return // another loop is already running
	}
	defer p.likedPlaylistURIRunning.Store(false)

	budget := p.likedPlaylistBudget
	if budget <= 0 {
		budget = defaultLikedPlaylistBudget
	}
	initialDelay := p.likedPlaylistInitialDelay
	if initialDelay <= 0 {
		initialDelay = defaultLikedPlaylistInitialDelay
	}
	maxDelay := p.likedPlaylistMaxDelay
	if maxDelay <= 0 {
		maxDelay = likedPlaylistMaxRetryDelay
	}

	start := time.Now()
	delay := initialDelay
	attempt := 0
	for {
		if !time.Now().Before(start.Add(budget)) {
			p.app.log.Warnf("play: background liked-playlist-uri resolution gave up after %d attempts (%s of the %s budget) (rate limited?)",
				attempt, time.Since(start).Round(time.Second), budget)
			return
		}
		attempt++

		if p.cachedLikedPlaylistURI() != "" {
			return // resolved in the meantime (play path or an earlier run)
		}

		attemptFn := p.fetchAndValidateLikedPlaylistURIFn
		if attemptFn == nil {
			attemptFn = p.fetchAndValidateLikedPlaylistURI
		}
		ctx, cancel := context.WithTimeout(context.Background(), likedPlaylistAttemptTimeout)
		uri := attemptFn(ctx)
		cancel()
		if uri != "" {
			p.setLikedPlaylistURI(uri)
			p.app.log.Infof("play: persisted liked-songs playlist uri %s (background)", uri)
			return
		}

		if attempt%10 == 0 {
			p.app.log.Infof("play: background liked-playlist-uri attempt %d failed, %s elapsed, retrying in %s",
				attempt, time.Since(start).Round(time.Second), delay)
		} else {
			p.app.log.Debugf("play: background liked-playlist-uri attempt %d failed, retrying in %s", attempt, delay)
		}

		select {
		case <-stop:
			return
		case <-time.After(delay):
		}

		// ramp the delay per consecutive failure, capped
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}

// fetchAndValidateLikedPlaylistURI runs one resolution attempt: one libraryV3
// pathfinder query (the same shape me/playlists sends), a scoped scan of its
// Liked-Songs pseudo item for the nested real playlist uri, and a validating
// count query that accepts the candidate only with tracks. Returns "" when any
// step fails or finds nothing.
func (p *AppPlayer) fetchAndValidateLikedPlaylistURI(ctx context.Context) string {
	body := p.pfBody("libraryV3", map[string]any{
		"filters":                      []string{"Playlists"},
		"order":                        nil,
		"textFilter":                   "",
		"features":                     []string{"LIKED_SONGS", "YOUR_EPISODES_V2", "PRERELEASES", "EVENTS"},
		"limit":                        50, // me/playlists' default page — the pseudo item rides it
		"offset":                       0,
		"flatten":                      true,
		"expandedFolders":              []string{},
		"folderUri":                    nil,
		"includeFoldersWhenFlattening": false,
	})
	data, err := p.pathfinderQueryEx(ctx, body, false)
	if err != nil {
		p.app.log.Debugf("play: liked-playlist libraryV3 query failed: %v", err)
		return ""
	}
	uri := p.scanLikedPlaylistURI(data)
	if uri == "" {
		// the current PseudoPlaylist payload carries no nested playlist uri
		// (issue #15) — fall through to the child-entities discovery probe
		return p.probeLookupChildEntities(ctx)
	}
	total, ok := p.fetchPlaylistCount(ctx, uri)
	if !ok || total <= 0 {
		p.app.log.Debugf("play: liked-playlist candidate %s failed validation (total=%d ok=%v)", uri, total, ok)
		return ""
	}
	return uri
}

// buildShuffleCommand assembles the connect set_options command for the
// shuffle state (issue #39, verified wire protocol from the official Linux
// client bundle + production spotiplay — NOT the legacy set_shuffling_context
// endpoint, which 400s). Both fields are ALWAYS present so the receiver never
// has to guess which half of the state the sender is talking about:
//
//	state        shuffling_context  modes.context_enhancement
//	off          false              "NONE"
//	plain on     true               "NONE"
//	smart on     true               "RECOMMENDATION"
//
// Pure function of the request data so the wire contract stays unit-testable
// without a live cluster.
func buildShuffleCommand(data ApiRequestDataShuffle) connectCommand {
	shuffling := false
	enhancement := "NONE"
	if data.Shuffle {
		shuffling = true
		if data.Smart != nil && *data.Smart {
			enhancement = "RECOMMENDATION"
		}
	}
	return connectCommand{
		Endpoint:         "set_options",
		ShufflingContext: &shuffling,
		Modes:            map[string]string{smartShuffleModeKey: enhancement},
	}
}

// sendActiveDeviceCommand sends to the active device in the user's cluster
func (p *AppPlayer) sendActiveDeviceCommand(ctx context.Context, cmd connectCommand) error {
	rs := p.state.remoteState
	if rs == nil || rs.DeviceId == "" {
		return fmt.Errorf("no active remote device known yet")
	}
	// always target the current active device
	return p.sendDeviceCommand(ctx, rs.DeviceId, rs.DeviceName, cmd)
}

// sendDeviceCommand sends a connect player command to an explicit device id.
func (p *AppPlayer) sendDeviceCommand(ctx context.Context, deviceId, deviceName string, cmd connectCommand) error {
	if p.sendDeviceCommandFn != nil {
		return p.sendDeviceCommandFn(ctx, deviceId, deviceName, cmd)
	}
	if deviceId == "" {
		return fmt.Errorf("no target device")
	}
	if deviceId == p.app.deviceId {
		return fmt.Errorf("target device is us; cannot remote-control self")
	}
	if !p.hasSpotConnId {
		return fmt.Errorf("dealer not connected (no spotify-connection-id)")
	}

	body, err := json.Marshal(connectCommandEnvelope{Command: cmd})
	if err != nil {
		return fmt.Errorf("marshal connect command: %w", err)
	}

	if err := p.sess.Spclient().SendPlayerCommand(ctx, p.app.deviceId, deviceId, p.spotConnId, body); err != nil {
		return fmt.Errorf("send %s to %s: %w", cmd.Endpoint, deviceId, err)
	}
	p.app.log.Debugf("observer: sent %s to %s (%s)", cmd.Endpoint, deviceId, deviceName)
	if cmd.Endpoint == "set_options" {
		// issue #39 instrumentation: log the full outgoing shuffle envelope
		// (command-level, not per-poll) for on-device correlation.
		p.app.log.Debugf("observer: set_options shuffle envelope to %s (%s): %s", deviceId, deviceName, string(body))
	}
	return nil
}

// resumeLastDevice resumes playback on the most-recent active device
func (p *AppPlayer) resumeLastDevice(ctx context.Context) error {
	targetId := p.state.lastActiveDeviceId
	if targetId == "" {
		return ErrNotFound
	}

	present := false
	for _, d := range p.state.connectDevices {
		if d.Id == targetId {
			present = true
			break
		}
	}
	if !present {
		return ErrNotFound
	}

	return p.sendDeviceCommand(ctx, targetId, p.state.lastActiveDeviceName, connectCommand{Endpoint: "resume"})
}

// sendActiveDeviceVolume sets the active device's volume using a connect-state endpoint
func (p *AppPlayer) sendActiveDeviceVolume(ctx context.Context, volume int64) error {
	rs := p.state.remoteState
	if rs == nil || rs.DeviceId == "" {
		return fmt.Errorf("no active remote device known yet")
	}
	if rs.DeviceId == p.app.deviceId {
		return fmt.Errorf("active device is us; cannot remote-control self")
	}
	if !p.hasSpotConnId {
		return fmt.Errorf("dealer not connected (no spotify-connection-id)")
	}

	body, err := json.Marshal(map[string]int64{"volume": volume})
	if err != nil {
		return fmt.Errorf("marshal volume: %w", err)
	}

	if err := p.sess.Spclient().SetConnectVolume(ctx, p.app.deviceId, rs.DeviceId, p.spotConnId, body); err != nil {
		return fmt.Errorf("set volume on %s: %w", rs.DeviceId, err)
	}
	p.app.log.Debugf("observer: set volume %d on %s (%s)", volume, rs.DeviceId, rs.DeviceName)
	return nil
}

type transferOptions struct {
	RestorePaused string `json:"restore_paused"`
}

type transferBody struct {
	TransferOptions transferOptions `json:"transfer_options"`
	InteractionId   string          `json:"interaction_id"`
	CommandId       string          `json:"command_id"`
}

// moves the current playback session to targetDeviceId
func (p *AppPlayer) sendTransfer(ctx context.Context, targetDeviceId string) error {
	if targetDeviceId == "" {
		return fmt.Errorf("transfer requires a target device id")
	}
	if targetDeviceId == p.app.deviceId {
		return fmt.Errorf("cannot transfer to ourselves (observer cannot play)")
	}
	if !p.hasSpotConnId {
		return fmt.Errorf("dealer not connected (no spotify-connection-id)")
	}

	body, err := json.Marshal(transferBody{
		TransferOptions: transferOptions{RestorePaused: "restore"},
		InteractionId:   randomCommandId(),
		CommandId:       randomCommandId(),
	})
	if err != nil {
		return fmt.Errorf("marshal transfer: %w", err)
	}

	if err := p.sess.Spclient().TransferConnect(ctx, p.app.deviceId, targetDeviceId, p.spotConnId, body); err != nil {
		return fmt.Errorf("transfer to %s: %w", targetDeviceId, err)
	}
	p.app.log.Debugf("observer: transferred playback to %s", targetDeviceId)
	return nil
}

func convertSpotifyImageUrl(s string) string {
	if strings.HasPrefix(s, "spotify:image:") {
		return "https://i.scdn.co/image/" + strings.TrimPrefix(s, "spotify:image:")
	}
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") {
		return s
	}
	return "https://" + s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (p *AppPlayer) Close() {
	select {
	case p.stop <- struct{}{}:
	default:
	}
	p.sess.Close()
}

// handleLyricsAsync resolves the track metadata synchronously
// keeps slow lyrics HTTP off the player loop so it never stalls the dealer keepalive/messages
func (p *AppPlayer) handleLyricsAsync(ctx context.Context, req ApiRequest) {
	data := req.Data.(ApiRequestDataLyrics)

	// fetch the synced transcript by episode id
	if data.Episode {
		lp := p.lyricsProvider
		go func() {
			result, err := lp.FetchEpisodeText(ctx, data.TrackId)
			if err != nil {
				if errors.Is(err, ErrNoLyrics) {
					req.Reply(nil, ErrNotFound)
					return
				}
				req.Reply(nil, fmt.Errorf("episode text fetch failed: %w", err))
				return
			}
			req.Reply(result, nil)
		}()
		return
	}

	trackName := data.TrackName
	artistName := data.ArtistName
	albumName := data.AlbumName
	durationMs := data.DurationMs

	if trackName == "" || artistName == "" {
		if rs := p.state.remoteState; rs != nil {
			if trackName == "" {
				trackName = rs.TrackName
			}
			if artistName == "" {
				artistName = rs.TrackArtist
			}
			if albumName == "" {
				albumName = rs.TrackAlbum
			}
			if durationMs == 0 {
				durationMs = int(rs.Duration)
			}
		}
	}

	if trackName == "" {
		req.Reply(nil, fmt.Errorf("track name required (provide ?track= param or wait for observer state)"))
		return
	}

	lp := p.lyricsProvider
	go func() {
		result, err := lp.FetchLyrics(ctx, data.TrackId, trackName, artistName, albumName, durationMs, data.Richsync)
		if err != nil {
			if errors.Is(err, ErrNoLyrics) {
				req.Reply(nil, ErrNotFound)
				return
			}
			req.Reply(nil, fmt.Errorf("lyrics fetch failed: %w", err))
			return
		}
		req.Reply(result, nil)
	}()
}

func (p *AppPlayer) Run(ctx context.Context, apiRecv <-chan ApiRequest) {
	// Signal the API server that we are now consuming the request channel
	p.app.server.SetPlayerReady(true)
	defer p.app.server.SetPlayerReady(false)

	// expose ourselves to app level actions
	p.app.currentPlayer.Store(p)
	defer p.app.currentPlayer.CompareAndSwap(p, nil)

	// issue #56: the play path needs the REAL per-user liked-songs playlist uri
	// (the bare pseudo context is rejected by Connect receivers). A CI-baked
	// config value (seedBakedLikedPlaylistURI) is applied first; only if the
	// state is still empty does the background resolver run — resolve + persist
	// once per app start, single-flight: a second trigger (me/playlists scan,
	// re-pair) is a no-op while it runs.
	if p.cachedLikedPlaylistURI() == "" {
		p.seedBakedLikedPlaylistURI()
	}
	if p.cachedLikedPlaylistURI() == "" {
		go p.resolveLikedPlaylistURIInBackground(ctx.Done())
	}

	p.lyricsProvider = NewLyricsProvider(p.app.log, func(ctx context.Context, force bool) (string, error) {
		return p.sess.Spclient().GetAccessToken(ctx, force)
	})
	p.app.log.Infof("lyrics provider initialized")

	p.queueResolver = newQueueResolver(p.app.log, p.sess.Spclient(), p.queueResolvedCh, p.app.cfg.ImageSize, p.queueWebArt)
	p.metaResolvedCh = make(chan resolvedTrackMeta, 4)

	apRecv := p.sess.Accesspoint().Receive(ap.PacketTypeProductInfo, ap.PacketTypeCountryCode)
	msgRecv := p.sess.Dealer().ReceiveMessage("hm://pusher/v1/connections/", "hm://connect-state/v1/", "hm://playlist/")
	reqRecv := p.sess.Dealer().ReceiveRequest("hm://connect-state/v1/player/command")

	heartbeat := time.NewTicker(connectStateHeartbeatInterval)
	defer heartbeat.Stop()
	// issue #127: timer instead of ticker — the interval backs off after
	// failures (see connectDevicePollInterval)
	connectDevicePollTimer := time.NewTimer(connectDevicePollInterval)
	defer connectDevicePollTimer.Stop()

	// issue #134: 1/s Music Assistant observer poll - a no-op unless the
	// settings blob selects MA mode (see maPollTick)
	maPollTimer := time.NewTimer(maPollInterval)
	defer maPollTimer.Stop()
	connectDevicePollEvery := connectDevicePollInterval

	for {
		select {
		case <-ctx.Done():
			p.sess.Close()
			return
		case <-p.stop:
			return
		case <-heartbeat.C:
			p.heartbeatConnectState()
		case <-connectDevicePollTimer.C:
			pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := p.refreshKnownConnectDevices(pctx)
			cancel()
			if err != nil {
				if connectDevicePollEvery < connectDevicePollMax {
					connectDevicePollEvery *= 2
					if connectDevicePollEvery > connectDevicePollMax {
						connectDevicePollEvery = connectDevicePollMax
					}
				}
			} else {
				connectDevicePollEvery = connectDevicePollInterval
			}
			connectDevicePollTimer.Reset(connectDevicePollEvery)
		case <-maPollTimer.C:
			p.maPollTick(ctx)
			maPollTimer.Reset(maPollInterval)
		case pkt, ok := <-apRecv:
			if !ok {
				p.app.log.Warnf("accesspoint receiver closed")
				apRecv = nil
				continue
			}
			if err := p.handleAccesspointPacket(pkt.Type, pkt.Payload); err != nil {
				p.app.log.Warnf("failed handling accesspoint packet: %v", err)
			}
		case msg, ok := <-msgRecv:
			if !ok {
				p.app.log.Warnf("dealer message receiver closed")
				msgRecv = nil
				continue
			}
			if err := p.handleDealerMessage(ctx, msg); err != nil {
				p.app.log.Warnf("failed handling dealer message: %v", err)
			}
		case cluster := <-p.clusterCh:
			// cluster snapshot from a put_state response
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			p.handleCluster(cctx, cluster)
			cancel()
		case req, ok := <-reqRecv:
			if !ok {
				p.app.log.Warnf("dealer request receiver closed")
				reqRecv = nil
				continue
			}
			if err := p.handleDealerRequest(ctx, req); err != nil {
				p.app.log.Warnf("failed handling dealer request: %v", err)
				req.Reply(false)
			} else {
				req.Reply(true)
			}
		case req, ok := <-apiRecv:
			if !ok {
				apiRecv = nil
				continue
			}
			// fetching lyrics sometimes block the HTTP connection between the ui
			// for seconds at a time in cases where fetching lyrics take too long (no lyrics for several songs in succession)
			// having it inlione stalls this loop that keeps the dealer keepalive/messages
			if req.Type == ApiRequestTypeLyrics {
				p.handleLyricsAsync(ctx, req)
				continue
			}
			data, err := p.handleApiRequest(ctx, req)
			req.Reply(data, err)
		case meta := <-p.metaResolvedCh:
			// background current track metadata
			if p.metaResolveInFlight == meta.uri {
				p.metaResolveInFlight = ""
			}
			if meta.artist == "" && meta.name == "" && meta.imageUrl == "" {
				p.metaResolveFailedUri = meta.uri
			}
			if rs := p.state.remoteState; rs != nil && rs.TrackUri == meta.uri {
				updated := *rs
				changed := false
				if meta.artist != "" && updated.TrackArtist == "" {
					updated.TrackArtist = meta.artist
					changed = true
				}
				if updated.TrackAlbum == "" {
					if alb := firstNonEmpty(meta.album, updated.RawMetadata["album_title"]); alb != "" {
						updated.TrackAlbum = alb
						changed = true
					}
				}
				if meta.name != "" && updated.TrackName == "" {
					updated.TrackName = meta.name
					changed = true
				}
				if meta.imageUrl != "" && updated.TrackImageUrl == "" {
					updated.TrackImageUrl = meta.imageUrl
					changed = true
				}
				if changed {
					updated.Position = updated.RemotePosition()
					p.state.remoteState = &updated
					p.app.server.Emit(&ApiEvent{
						Type: ApiEventTypeObserverStateChanged,
						Data: &updated,
					})
				}
			}
		case <-p.queueResolvedCh:
			// Background queue-metadata resolution landed
			if rs := p.state.remoteState; rs != nil && p.queueResolver != nil {
				updated := *rs
				updated.NextTracks = append([]QueueTrack(nil), rs.NextTracks...)
				updated.PrevTracks = append([]QueueTrack(nil), rs.PrevTracks...)
				p.queueResolver.applyCache(updated.NextTracks)
				p.queueResolver.applyCache(updated.PrevTracks)
				// issue #50: newly resolved covers land in the cache too — apply
				// them to the first-N cards (schedule=false: everything here was
				// already scheduled in updateRemoteState, re-scheduling would
				// just leak stale pending markers)
				p.queueResolver.applyArtBackfill(updated.NextTracks, false)
				updated.Position = updated.RemotePosition()
				p.state.remoteState = &updated
				p.app.server.Emit(&ApiEvent{
					Type: ApiEventTypeObserverStateChanged,
					Data: &updated,
				})
			}
		case res := <-p.queueExpandedCh:
			// bug32: a background fetch of the active context's track list
			// landed — the cache now holds it, so re-derive the full upcoming
			// queue for the current remote state (expandQueue hits the cache
			// path; no new fetch) and re-emit so the UI picks it up without
			// waiting for the next cluster push
			p.app.log.Debugf("queue expand: result for %s received (%d tracks)", res.contextUri, res.total)
			if rs := p.state.remoteState; rs != nil {
				before := len(rs.NextTracks)
				p.expandQueue(rs)
				if len(rs.NextTracks) != before {
					updated := *rs
					updated.NextTracks = append([]QueueTrack(nil), rs.NextTracks...)
					updated.Position = updated.RemotePosition()
					p.state.remoteState = &updated
					p.app.server.Emit(&ApiEvent{
						Type: ApiEventTypeObserverStateChanged,
						Data: &updated,
					})
				}
			}
		}
	}
}
