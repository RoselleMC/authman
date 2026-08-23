package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/RoselleMC/authman/internal/playermsg"
	"github.com/RoselleMC/authman/internal/publicip"
	"github.com/RoselleMC/authman/limbo"
	"github.com/RoselleMC/authman/limbo/dialog"
	"github.com/RoselleMC/authman/limbo/protocol/limbo"
	protocolpack "github.com/RoselleMC/authman/limbo/protocol/pack"
	"github.com/RoselleMC/authman/limbo/world/schematic"
	"go.minekube.com/common/minecraft/component"
	"golang.org/x/net/websocket"
)

const version = "0.1.0-dev"

var miniMessageLineBreakRE = regexp.MustCompile(`(?i)\r\n|\r|\n|<\s*(?:newline|br)\s*/?>`)

type config struct {
	Listen         string
	CoreURL        string
	NodeToken      string
	NodeName       string
	Schematic      string
	WorldID        string
	SourceID       string
	DefaultHost    string
	LoginMode      string
	OnlineServerID string
	LogLevel       string
	ProxyTrusted   string
	ProxyTimeoutMS int64
}

type portal struct {
	cfg            config
	client         *coreClient
	nodeID         string
	locked         bool
	runtime        map[string]any
	logger         *slog.Logger
	fallbackWorld  limbgo.World
	fallbackSpawn  limbgo.SpawnTarget
	worldsMu       sync.RWMutex
	worlds         map[string]cachedWorld
	msgMu          sync.RWMutex
	messages       map[string]string
	dialogs        map[string]playermsg.DialogDoc
	targetsMu      sync.RWMutex
	targetNames    map[string]string
	targetMessages map[string]playerMessagesPayload
	authMu         sync.Mutex
	authed         map[limbgo.PlayerSession]authedSession
	verifiedJoins  map[string][]verifiedJoinState
	preJoinResolve map[string][]preJoinResolveState
	restartCh      chan string
	protocols      *protocolpack.Store
	protocolSyncMu sync.Mutex
	protocolMu     sync.RWMutex
	protocolError  string
}

// authedSession remembers that THIS connection already proved its passport so
// the profile dialogs can act without re-authenticating. It is keyed by the
// live PlayerSession instance (one per connection) rather than by a derivable
// identity, so a second connection — even one claiming the same offline name,
// whose offline UUID is deterministic — can never inherit this grant. The
// resolved passport id is stored so downstream profile operations bind to the
// exact passport that authenticated, not a re-resolved login name.
type authedSession struct {
	passportID string
	username   string
	expires    time.Time
}

type verifiedJoinState struct {
	passportID          string
	passportPreexisting bool
	expires             time.Time
}

type preJoinResolveState struct {
	resolved resolveResponse
	err      error
	expires  time.Time
}

func (p *portal) markAuthed(session limbgo.PlayerSession, passportID, username string) {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	now := time.Now()
	for key, st := range p.authed {
		if now.After(st.expires) {
			delete(p.authed, key)
		}
	}
	p.authed[session] = authedSession{passportID: passportID, username: username, expires: now.Add(10 * time.Minute)}
}

func (p *portal) authedState(session limbgo.PlayerSession) (authedSession, bool) {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	st, ok := p.authed[session]
	if !ok || time.Now().After(st.expires) {
		delete(p.authed, session)
		return authedSession{}, false
	}
	return st, true
}

func (p *portal) clearAuthed(session limbgo.PlayerSession) {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	delete(p.authed, session)
}

func verifiedJoinKey(uuid, remoteIP, host string) string {
	return strings.ToLower(strings.TrimSpace(uuid)) + "|" + strings.TrimSpace(remoteIP) + "|" + targetHostKey(host)
}

func (p *portal) cleanupVerifiedJoinsLocked(now time.Time) {
	for key, queue := range p.verifiedJoins {
		kept := queue[:0]
		for _, st := range queue {
			if now.Before(st.expires) {
				kept = append(kept, st)
			}
		}
		if len(kept) == 0 {
			delete(p.verifiedJoins, key)
			continue
		}
		p.verifiedJoins[key] = kept
	}
}

func (p *portal) rememberVerifiedJoin(profile limbgo.VerifiedProfile, proof limbgo.SessionProof, passportID string, passportPreexisting bool) {
	key := verifiedJoinKey(profile.UUID, proof.RemoteIP, proof.RequestedHost)
	if strings.TrimSpace(profile.UUID) == "" || strings.TrimSpace(key) == "||" {
		return
	}
	p.authMu.Lock()
	defer p.authMu.Unlock()
	now := time.Now()
	p.cleanupVerifiedJoinsLocked(now)
	p.verifiedJoins[key] = append(p.verifiedJoins[key], verifiedJoinState{
		passportID:          strings.TrimSpace(passportID),
		passportPreexisting: passportPreexisting,
		expires:             now.Add(2 * time.Minute),
	})
}

func (p *portal) consumeVerifiedJoin(player limbgo.Player) (verifiedJoinState, bool) {
	key := verifiedJoinKey(player.UUID, remoteIP(player.RemoteAddr), player.RequestedHost)
	if strings.TrimSpace(player.UUID) == "" || strings.TrimSpace(key) == "||" {
		return verifiedJoinState{}, false
	}
	p.authMu.Lock()
	defer p.authMu.Unlock()
	now := time.Now()
	p.cleanupVerifiedJoinsLocked(now)
	queue := p.verifiedJoins[key]
	if len(queue) == 0 {
		return verifiedJoinState{}, false
	}
	st := queue[0]
	if len(queue) == 1 {
		delete(p.verifiedJoins, key)
	} else {
		p.verifiedJoins[key] = append([]verifiedJoinState(nil), queue[1:]...)
	}
	return st, true
}

func (p *portal) peekVerifiedJoin(player limbgo.Player) (verifiedJoinState, bool) {
	key := verifiedJoinKey(player.UUID, remoteIP(player.RemoteAddr), player.RequestedHost)
	if strings.TrimSpace(player.UUID) == "" || strings.TrimSpace(key) == "||" {
		return verifiedJoinState{}, false
	}
	p.authMu.Lock()
	defer p.authMu.Unlock()
	p.cleanupVerifiedJoinsLocked(time.Now())
	queue := p.verifiedJoins[key]
	if len(queue) == 0 {
		return verifiedJoinState{}, false
	}
	return queue[0], true
}

func (p *portal) rememberPreJoinResolve(player limbgo.Player, resolved resolveResponse) {
	p.rememberPreJoinResolveState(player, preJoinResolveState{resolved: resolved})
}

func (p *portal) rememberPreJoinResolveFailure(player limbgo.Player, err error) {
	p.rememberPreJoinResolveState(player, preJoinResolveState{err: err})
}

func (p *portal) rememberPreJoinResolveState(player limbgo.Player, state preJoinResolveState) {
	key := verifiedJoinKey(player.UUID, remoteIP(player.RemoteAddr), player.RequestedHost)
	if strings.TrimSpace(key) == "||" {
		return
	}
	p.authMu.Lock()
	defer p.authMu.Unlock()
	if p.preJoinResolve == nil {
		p.preJoinResolve = map[string][]preJoinResolveState{}
	}
	now := time.Now()
	p.cleanupPreJoinResolveLocked(now)
	state.expires = now.Add(30 * time.Second)
	p.preJoinResolve[key] = append(p.preJoinResolve[key], state)
}

func (p *portal) consumePreJoinResolve(player limbgo.Player) (resolveResponse, error, bool) {
	key := verifiedJoinKey(player.UUID, remoteIP(player.RemoteAddr), player.RequestedHost)
	if strings.TrimSpace(key) == "||" {
		return resolveResponse{}, nil, false
	}
	p.authMu.Lock()
	defer p.authMu.Unlock()
	p.cleanupPreJoinResolveLocked(time.Now())
	queue := p.preJoinResolve[key]
	if len(queue) == 0 {
		return resolveResponse{}, nil, false
	}
	state := queue[0]
	if len(queue) == 1 {
		delete(p.preJoinResolve, key)
	} else {
		p.preJoinResolve[key] = append([]preJoinResolveState(nil), queue[1:]...)
	}
	return state.resolved, state.err, true
}

func (p *portal) cleanupPreJoinResolveLocked(now time.Time) {
	for key, queue := range p.preJoinResolve {
		kept := queue[:0]
		for _, state := range queue {
			if now.Before(state.expires) {
				kept = append(kept, state)
			}
		}
		if len(kept) == 0 {
			delete(p.preJoinResolve, key)
		} else {
			p.preJoinResolve[key] = kept
		}
	}
}

type cachedWorld struct {
	sha256 string
	world  limbgo.World
	spawn  limbgo.SpawnTarget
}

func main() {
	var cfg config
	flag.StringVar(&cfg.Listen, "listen", getenv("AUTHMAN_LIMBO_LISTEN", ":25565"), "listen address")
	flag.StringVar(&cfg.CoreURL, "core-url", getenv("AUTHMAN_CORE_URL", "http://127.0.0.1:8080"), "Authman Core URL")
	flag.StringVar(&cfg.NodeToken, "node-token", getenv("AUTHMAN_NODE_TOKEN", ""), "Authman node token")
	flag.StringVar(&cfg.NodeName, "node-name", getenv("AUTHMAN_NODE_NAME", "limbo-portal"), "node display name")
	flag.StringVar(&cfg.Schematic, "schematic", getenv("AUTHMAN_LIMBO_SCHEMATIC", ""), "optional limbo schematic file")
	flag.StringVar(&cfg.WorldID, "world-id", getenv("AUTHMAN_LIMBO_WORLD_ID", "authman"), "limbo world id")
	flag.StringVar(&cfg.SourceID, "source-id", getenv("AUTHMAN_LIMBO_SOURCE_ID", ""), "portal source id")
	flag.StringVar(&cfg.DefaultHost, "default-host", getenv("AUTHMAN_LIMBO_DEFAULT_HOST", ""), "default requested host")
	flag.StringVar(&cfg.LoginMode, "login-mode", getenv("AUTHMAN_LIMBO_LOGIN_MODE", "hybrid"), "limbo login mode: hybrid, offline, or online")
	flag.StringVar(&cfg.OnlineServerID, "online-server-id", getenv("AUTHMAN_LIMBO_ONLINE_SERVER_ID", "authman-limbo"), "serverId challenge used for online-mode session verification")
	flag.StringVar(&cfg.LogLevel, "log-level", getenv("AUTHMAN_LIMBO_LOG_LEVEL", "info"), "log level: debug, info, warn, or error")
	flag.StringVar(&cfg.ProxyTrusted, "proxy-trusted-proxies", getenv("AUTHMAN_LIMBO_PROXY_TRUSTED_PROXIES", ""), "comma-separated trusted PROXY protocol upstream IPs or CIDRs")
	flag.Int64Var(&cfg.ProxyTimeoutMS, "proxy-header-timeout-millis", getenvInt64("AUTHMAN_LIMBO_PROXY_HEADER_TIMEOUT_MILLIS", 5000), "PROXY protocol header read timeout in milliseconds")
	flag.Parse()

	if err := validateConfig(cfg); err != nil {
		fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(cfg.LogLevel),
	}))
	slog.SetDefault(logger)
	world, spawn, err := loadWorld(cfg)
	if err != nil {
		fatal(err)
	}
	protocols, err := protocolpack.NewDefaultStore()
	if err != nil {
		fatal(fmt.Errorf("load embedded protocol pack: %w", err))
	}
	p := &portal{
		cfg:            cfg,
		client:         newCoreClient(cfg),
		runtime:        map[string]any{},
		logger:         logger,
		fallbackWorld:  world,
		fallbackSpawn:  spawn,
		worlds:         map[string]cachedWorld{},
		authed:         map[limbgo.PlayerSession]authedSession{},
		verifiedJoins:  map[string][]verifiedJoinState{},
		preJoinResolve: map[string][]preJoinResolveState{},
		messages:       map[string]string{},
		dialogs:        map[string]playermsg.DialogDoc{},
		targetNames:    map[string]string{},
		targetMessages: map[string]playerMessagesPayload{},
		protocols:      protocols,
	}
	if err := p.heartbeat(context.Background()); err != nil {
		logger.Warn("initial Authman heartbeat failed; portal starts locked", "err", err)
		p.setLocked(true)
	}
	p.restartCh = make(chan string, 1)

	motd, err := limbgo.ParseMiniMessage("<green>Authman</green> <gray>login portal</gray>")
	if err != nil {
		fatal(err)
	}
	router := limbo.Router{
		MOTD:                motd,
		VersionName:         "Authman Limbo",
		MaxPlayers:          1000,
		StatusProvider:      limbgo.StatusProviderFunc(p.status),
		StatusRateLimiter:   limbgo.NewRateLimiter(limbgo.RateLimitConfig{Requests: 60, Window: time.Second}),
		LoginMode:           p.loginMode(),
		LoginDecisionPolicy: limbgo.LoginPolicyV2Func(p.resolveLoginDecision),
		SessionVerifier:     limbgo.SessionVerifierFunc(p.verifySession),
		OnlineServerID:      cfg.OnlineServerID,
		ProtocolPolicy: limbgo.ProtocolPolicyFunc(func(_ context.Context, req limbgo.ProtocolRequest) error {
			if req.ProtocolKnown && req.PortalDialog {
				return nil
			}
			// No player name exists at handshake time; strip the token.
			return limbgo.RejectProtocol(p.message("limbo.kick.client_too_old", map[string]string{"player": ""}))
		}),
		ProtocolPackSource: protocols,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go p.heartbeatLoop(ctx)
	go p.eventLoop(ctx)

	if err := p.runServerLoop(ctx, router); err != nil {
		fatal(err)
	}
}

func loadWorld(cfg config) (limbgo.World, limbgo.SpawnTarget, error) {
	if strings.TrimSpace(cfg.Schematic) == "" {
		world := limbgo.DefaultWorld(cfg.WorldID)
		spawn := limbgo.DefaultSpawn(world.ID())
		spawn.GameMode = limbgo.GameModeAdventure
		return world, spawn, nil
	}
	world, err := schematic.LoadFile(cfg.Schematic, schematic.Options{WorldID: cfg.WorldID})
	if err != nil {
		return nil, limbgo.SpawnTarget{}, fmt.Errorf("load schematic: %w", err)
	}
	return world, limbgo.SpawnTarget{
		World:    world.ID(),
		Position: limbgo.Vec3{X: 0, Y: 65, Z: 0},
		GameMode: limbgo.GameModeAdventure,
	}, nil
}

func (p *portal) runServerLoop(ctx context.Context, router limbo.Router) error {
	for {
		server, err := p.newServer(router)
		if err != nil {
			return err
		}
		errCh := make(chan error, 1)
		serverCtx, cancelServer := context.WithCancel(ctx)
		go func() {
			errCh <- server.ListenAndServe(serverCtx)
		}()

		select {
		case err := <-errCh:
			cancelServer()
			if ctx.Err() != nil {
				return nil
			}
			return err
		case reason := <-p.restartCh:
			p.logger.Info("restarting Authman limbo listener", "reason", reason)
			cancelServer()
			shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
			if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, net.ErrClosed) {
				p.logger.Warn("Authman limbo listener shutdown failed", "err", err)
			}
			cancelShutdown()
			if err := waitServerExit(errCh, 5*time.Second); err != nil {
				p.logger.Warn("Authman limbo listener did not stop cleanly", "err", err)
			}
		case <-ctx.Done():
			cancelServer()
			shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
			if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, net.ErrClosed) {
				p.logger.Warn("Authman limbo listener shutdown failed", "err", err)
			}
			cancelShutdown()
			_ = waitServerExit(errCh, 5*time.Second)
			return nil
		}
	}
}

func (p *portal) newServer(router limbo.Router) (*limbgo.Server, error) {
	proxyProtocol := p.proxyProtocolConfig()
	if proxyProtocol.Enabled {
		trustedMode := strings.Join(proxyProtocol.TrustedProxies, ",")
		if !proxyProtocol.RestrictTrustedProxies {
			trustedMode = "all"
			p.logger.Warn("PROXY protocol mode enabled without trusted proxy restrictions")
		} else if trustedMode == "" {
			trustedMode = "none"
		}
		p.logger.Info("PROXY protocol mode enabled", "required", proxyProtocol.Required, "restrict_trusted_proxies", proxyProtocol.RestrictTrustedProxies, "trusted_proxies", trustedMode)
	}
	return limbgo.NewServer(limbgo.Config{
		Addr:           p.cfg.Listen,
		ProtocolRouter: router,
		JoinResolver:   limbgo.JoinResolverFunc(p.resolveJoin),
		Events: limbgo.PlayerEventHandlerFuncs{
			Configuration: p.handleConfiguration,
			Join:          p.handleJoin,
			DialogClick:   p.handleDialogClick,
			Chat:          p.handleChat,
		},
		ProxyProtocol: proxyProtocol,
		Logger:        p.logger,
	})
}

// handleConfiguration performs the no-interaction path before Limbo resolves
// a world or sends registry and chunk data. It only terminates this phase when
// the same auth policy that skips the login dialog yields exactly one profile.
func (p *portal) handleConfiguration(ctx context.Context, session limbgo.PlayerSession, event *limbgo.ConfigurationEvent) error {
	started := time.Now()
	player := session.Player()
	caps := session.Capabilities()
	if p.isLocked() || !caps.StoreCookie || !caps.Transfer {
		return nil
	}

	resolved, err := p.client.resolvePlayer(ctx, player)
	if err != nil {
		var coreErr coreAPIError
		if errors.As(err, &coreErr) && coreErr.Status == http.StatusNotFound {
			p.rememberPreJoinResolveFailure(player, err)
		}
		p.logResolvePlayerFailure("limbo configuration fast path resolve failed; continuing to limbo", "configuration_fast_path", player, err, "decision", "continue_to_limbo")
		return nil
	}

	premiumPassportPreexisting := false
	verifiedJoinPassportID := ""
	if player.Verified {
		if verifiedJoin, ok := p.peekVerifiedJoin(player); ok {
			verifiedJoinPassportID = verifiedJoin.passportID
			premiumPassportPreexisting = verifiedJoin.passportPreexisting &&
				(strings.TrimSpace(verifiedJoin.passportID) == "" || verifiedJoin.passportID == resolved.Passport.ID)
		}
	}
	skip, reason := shouldSkipLoginDialog(resolved, "", premiumPassportPreexisting)
	if !skip || len(resolved.Profiles) != 1 {
		p.rememberPreJoinResolve(player, resolved)
		p.logResolvePlayerSuccess(
			"configuration_fast_path",
			player,
			resolved,
			"decision", "continue_to_limbo",
			"skip_login_dialog", skip,
			"skip_reason", reason,
			"verified_join_passport_id", verifiedJoinPassportID,
			"verified_join_preexisting", premiumPassportPreexisting,
		)
		return nil
	}

	host := requestedHost(player.RequestedHost, p.cfg.DefaultHost)
	playerIP := remoteIP(player.RemoteAddr)
	targetResult, err := p.client.resolveTarget(ctx, host, player.ProtocolVersion, playerIP)
	if err != nil {
		p.rememberPreJoinResolve(player, resolved)
		p.logResolvePlayerFailure("limbo configuration fast path target resolve failed; continuing to limbo", "configuration_fast_path", player, err, "decision", "continue_to_limbo", "skip_reason", reason)
		return nil
	}
	p.rememberTarget(host, targetResult.Target, targetResult.PlayerMessages)
	profile := resolved.Profiles[0]
	grant, err := p.client.createGrant(ctx, resolved.Passport.ID, profile.ID, profile.ProtocolName, targetResult.Target.ServerID, host, p.sourceID(), playerIP, player.ProtocolVersion)
	if err != nil {
		p.rememberPreJoinResolve(player, resolved)
		p.logResolvePlayerFailure("limbo configuration fast path grant failed; continuing to limbo", "configuration_fast_path", player, err, "decision", "continue_to_limbo", "skip_reason", reason, "profile_id", profile.ID)
		return nil
	}
	if err := session.StoreCookie(ctx, p.transferCookieKey(), []byte(grant.Token)); err != nil {
		return err
	}
	if err := session.Transfer(ctx, grant.Target.TransferHost, grant.Target.TransferPort); err != nil {
		return err
	}
	if player.Verified {
		_, _ = p.consumeVerifiedJoin(player)
	}
	p.logResolvePlayerSuccess(
		"configuration_fast_path",
		player,
		resolved,
		"decision", "transfer_before_world",
		"skip_reason", reason,
		"profile_id", profile.ID,
		"server_id", grant.Target.ServerID,
		"elapsed_ms", time.Since(started).Milliseconds(),
	)
	return nil
}

func waitServerExit(errCh <-chan error, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-errCh:
		return err
	case <-timer.C:
		return errors.New("timeout waiting for limbo listener shutdown")
	}
}

func (p *portal) heartbeatLoop(ctx context.Context) {
	for {
		if err := p.heartbeat(ctx); err != nil {
			p.logger.Warn("Authman heartbeat failed", "err", err)
		}
		if !sleepContext(ctx, p.heartbeatInterval()) {
			return
		}
	}
}

func (p *portal) heartbeat(ctx context.Context) error {
	before := p.protocolPackReport()
	res, err := p.client.heartbeat(ctx, before)
	if err != nil {
		return err
	}
	applyErr := p.applyHeartbeat(ctx, res)
	after := p.protocolPackReport()
	if !protocolPackReportChanged(before, after) {
		return applyErr
	}
	ack, reportErr := p.client.heartbeat(ctx, after)
	if reportErr != nil {
		return errors.Join(applyErr, fmt.Errorf("report protocol pack state: %w", reportErr))
	}
	if applyErr != nil {
		return applyErr
	}
	return p.applyHeartbeat(ctx, ack)
}

func (p *portal) applyHeartbeat(ctx context.Context, res heartbeatResponse) error {
	proxyBefore := p.proxyProtocolFingerprint()
	messages := res.PlayerMessages.Messages
	if messages == nil {
		messages = map[string]string{}
	}
	dialogs := res.PlayerMessages.Dialogs
	if dialogs == nil {
		dialogs = map[string]playermsg.DialogDoc{}
	}
	p.msgMu.Lock()
	p.nodeID = res.Node.ID
	p.runtime = res.RuntimeConfig
	p.locked = false
	p.messages = messages
	p.dialogs = dialogs
	p.msgMu.Unlock()
	proxyAfter := p.proxyProtocolFingerprint()
	if proxyBefore != proxyAfter {
		p.requestServerRestart("proxy_protocol_mode_changed")
	}
	return p.syncProtocolPack(ctx, res.ProtocolPack)
}

func (p *portal) eventLoop(ctx context.Context) {
	for {
		if !p.websocketEnabled() {
			if !sleepContext(ctx, p.heartbeatInterval()) {
				return
			}
			continue
		}
		if err := p.runEventStream(ctx); err != nil && !errors.Is(err, context.Canceled) {
			p.logger.Warn("Authman node event stream disconnected", "err", err)
		}
		wait := p.websocketReconnectMin()
		for {
			if !sleepContext(ctx, wait) {
				return
			}
			if !p.websocketEnabled() {
				break
			}
			if err := p.runEventStream(ctx); err != nil && !errors.Is(err, context.Canceled) {
				p.logger.Warn("Authman node event stream disconnected", "err", err)
				wait = minDuration(wait*2, p.websocketReconnectMax())
				continue
			}
			wait = p.websocketReconnectMin()
			break
		}
	}
}

func (p *portal) runEventStream(ctx context.Context) error {
	p.logger.Info("connecting Authman node event stream")
	ws, err := p.client.eventStream(ctx)
	if err != nil {
		return err
	}
	defer ws.Close()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		var event nodeEvent
		if err := websocket.JSON.Receive(ws, &event); err != nil {
			return err
		}
		switch event.Type {
		case "sync":
			before := p.protocolPackReport()
			if err := p.applyHeartbeat(ctx, event.Data); err != nil {
				p.logger.Warn("Authman protocol pack sync failed; keeping current snapshot", "err", err)
			}
			after := p.protocolPackReport()
			if protocolPackReportChanged(before, after) {
				if _, err := p.client.heartbeat(ctx, after); err != nil {
					p.logger.Warn("failed to report Authman protocol pack state", "err", err)
				}
			}
		case "revoked":
			p.logger.Warn("Authman node token revoked; portal locked")
			p.setLocked(true)
			return errors.New("node token revoked")
		case "ping":
			continue
		case "error":
			return fmt.Errorf("Authman node event error: %s", event.Error.Message)
		default:
			p.logger.Debug("ignored Authman node event", "type", event.Type)
		}
	}
}

func (p *portal) heartbeatInterval() time.Duration {
	p.msgMu.RLock()
	defer p.msgMu.RUnlock()
	seconds := clampInt(intFromMap(p.runtime, "heartbeat_interval_seconds"), 5, 3600)
	if seconds == 0 {
		seconds = 60
	}
	return time.Duration(seconds) * time.Second
}

func (p *portal) websocketEnabled() bool {
	p.msgMu.RLock()
	defer p.msgMu.RUnlock()
	return boolFromMap(p.runtime, "websocket_enabled", true)
}

func (p *portal) websocketReconnectMin() time.Duration {
	p.msgMu.RLock()
	defer p.msgMu.RUnlock()
	seconds := clampInt(intFromMap(p.runtime, "websocket_reconnect_min_seconds"), 1, 600)
	if seconds == 0 {
		seconds = 2
	}
	return time.Duration(seconds) * time.Second
}

func (p *portal) websocketReconnectMax() time.Duration {
	p.msgMu.RLock()
	defer p.msgMu.RUnlock()
	seconds := clampInt(intFromMap(p.runtime, "websocket_reconnect_max_seconds"), 1, 3600)
	if seconds == 0 {
		seconds = 60
	}
	return time.Duration(seconds) * time.Second
}

func (p *portal) proxyProtocolEnabled() bool {
	p.msgMu.RLock()
	defer p.msgMu.RUnlock()
	return boolFromMap(p.runtime, "proxy_protocol_enabled", false)
}

func (p *portal) proxyProtocolRestrictTrustedProxies() bool {
	p.msgMu.RLock()
	defer p.msgMu.RUnlock()
	return boolFromMap(p.runtime, "proxy_protocol_restrict_trusted_proxies", false)
}

func (p *portal) proxyProtocolTrustedProxies() []string {
	if !p.proxyProtocolRestrictTrustedProxies() {
		return nil
	}
	p.msgMu.RLock()
	value, ok := p.runtime["proxy_protocol_trusted_proxies"]
	p.msgMu.RUnlock()
	if !ok {
		return nil
	}
	text, _ := value.(string)
	return splitCSV(text)
}

func (p *portal) proxyProtocolHeaderTimeout() time.Duration {
	p.msgMu.RLock()
	defer p.msgMu.RUnlock()
	if _, ok := p.runtime["proxy_protocol_header_timeout_millis"]; ok {
		return time.Duration(intFromMap(p.runtime, "proxy_protocol_header_timeout_millis")) * time.Millisecond
	}
	return time.Duration(p.cfg.ProxyTimeoutMS) * time.Millisecond
}

func (p *portal) proxyProtocolConfig() limbgo.ProxyProtocolConfig {
	enabled := p.proxyProtocolEnabled()
	restrictTrustedProxies := p.proxyProtocolRestrictTrustedProxies()
	return limbgo.ProxyProtocolConfig{
		Enabled:                enabled,
		Required:               enabled,
		TrustedProxies:         p.proxyProtocolTrustedProxies(),
		RestrictTrustedProxies: restrictTrustedProxies,
		ReadHeaderTimeout:      p.proxyProtocolHeaderTimeout(),
	}
}

func (p *portal) proxyProtocolFingerprint() string {
	cfg := p.proxyProtocolConfig()
	return fmt.Sprintf("%t|%t|%t|%s|%s", cfg.Enabled, cfg.Required, cfg.RestrictTrustedProxies, strings.Join(cfg.TrustedProxies, ","), cfg.ReadHeaderTimeout)
}

func (p *portal) requestServerRestart(reason string) {
	if p.restartCh == nil {
		return
	}
	select {
	case p.restartCh <- reason:
	default:
		p.logger.Info("Authman limbo listener restart already pending", "reason", reason)
	}
}

func (p *portal) isLocked() bool {
	p.msgMu.RLock()
	defer p.msgMu.RUnlock()
	return p.locked
}

func (p *portal) setLocked(locked bool) {
	p.msgMu.Lock()
	p.locked = locked
	p.msgMu.Unlock()
}

func targetHostKey(host string) string {
	return canonicalRequestedHost(host)
}

func canonicalRequestedHost(value string) string {
	host := strings.ToLower(strings.TrimSpace(value))
	if host == "" {
		return ""
	}
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	return strings.TrimSuffix(host, ".")
}

func (messages playerMessagesPayload) hasData() bool {
	return len(messages.Messages) > 0 || len(messages.Dialogs) > 0
}

// rawMessage returns the effective MiniMessage source for a message key,
// preferring the Core-delivered value and falling back to built-in defaults.
func (p *portal) rawMessage(key string) string {
	p.msgMu.RLock()
	value := strings.TrimSpace(p.messages[key])
	p.msgMu.RUnlock()
	if value != "" {
		return value
	}
	return playermsg.Defaults("")[key]
}

func (p *portal) rawMessageForHost(host string, key string) string {
	if bundle, ok := p.targetMessageBundle(host); ok {
		if value := strings.TrimSpace(bundle.Messages[key]); value != "" {
			return value
		}
	}
	return p.rawMessage(key)
}

func (p *portal) rawMessageForSession(session limbgo.PlayerSession, key string) string {
	player := session.Player()
	host := requestedHost(player.RequestedHost, p.cfg.DefaultHost)
	return p.rawMessageForHost(host, key)
}

// message renders a configured message into a component with sanitized vars.
func (p *portal) message(key string, vars map[string]string) component.Component {
	return playermsg.RenderComponent(p.rawMessage(key), vars)
}

func (p *portal) messageForSession(session limbgo.PlayerSession, key string, vars map[string]string) component.Component {
	return playermsg.RenderComponent(p.rawMessageForSession(session, key), vars)
}

// dialogDoc returns the effective dialog document for a screen.
func (p *portal) dialogDoc(screen string) playermsg.DialogDoc {
	p.msgMu.RLock()
	doc, ok := p.dialogs[screen]
	p.msgMu.RUnlock()
	if ok && strings.TrimSpace(doc.Title) != "" {
		return doc
	}
	return playermsg.DefaultDialog(screen)
}

func (p *portal) dialogDocForHost(host string, screen string) playermsg.DialogDoc {
	if bundle, ok := p.targetMessageBundle(host); ok {
		if doc, ok := bundle.Dialogs[screen]; ok && strings.TrimSpace(doc.Title) != "" {
			return doc
		}
	}
	return p.dialogDoc(screen)
}

func (p *portal) dialogDocForSession(session limbgo.PlayerSession, screen string) playermsg.DialogDoc {
	player := session.Player()
	host := requestedHost(player.RequestedHost, p.cfg.DefaultHost)
	return p.dialogDocForHost(host, screen)
}

// rememberTarget caches the downstream display name per requested host so
// message placeholders and player-visible messages can use the resolved
// downstream server without extra Core round-trips.
func (p *portal) rememberTarget(host string, target downstreamTarget, messages playerMessagesPayload) {
	name := strings.TrimSpace(target.DisplayName)
	if name == "" {
		name = strings.TrimSpace(target.ServerID)
	}
	key := targetHostKey(host)
	if key == "" {
		return
	}
	p.targetsMu.Lock()
	if name != "" {
		p.targetNames[key] = name
	}
	if messages.hasData() {
		p.targetMessages[key] = messages
	} else {
		delete(p.targetMessages, key)
	}
	p.targetsMu.Unlock()
}

func (p *portal) targetName(host string) string {
	p.targetsMu.RLock()
	defer p.targetsMu.RUnlock()
	return p.targetNames[targetHostKey(host)]
}

func (p *portal) targetMessageBundle(host string) (playerMessagesPayload, bool) {
	p.targetsMu.RLock()
	defer p.targetsMu.RUnlock()
	bundle, ok := p.targetMessages[targetHostKey(host)]
	if !ok || !bundle.hasData() {
		return playerMessagesPayload{}, false
	}
	return bundle, true
}

func (p *portal) ensureSessionTarget(ctx context.Context, session limbgo.PlayerSession) {
	player := session.Player()
	host := requestedHost(player.RequestedHost, p.cfg.DefaultHost)
	if host == "" {
		return
	}
	resolved, err := p.client.resolveTarget(ctx, host, player.ProtocolVersion, remoteIP(player.RemoteAddr))
	if err != nil {
		p.logger.Warn("failed to resolve limbo target for session display", append(playerLogAttrs(player), "host", host, "err", err)...)
		return
	}
	p.rememberTarget(host, resolved.Target, resolved.PlayerMessages)
	p.logger.Debug("resolved limbo target for session display", append(playerLogAttrs(player), "host", host, "server_id", resolved.Target.ServerID)...)
}

func (p *portal) loginMode() limbgo.LoginMode {
	switch strings.ToLower(strings.TrimSpace(p.cfg.LoginMode)) {
	case string(limbgo.LoginModeOnline):
		return limbgo.LoginModeOnline
	case string(limbgo.LoginModeHybrid):
		return limbgo.LoginModeHybrid
	case string(limbgo.LoginModeOffline):
		return limbgo.LoginModeOffline
	default:
		return limbgo.LoginModeHybrid
	}
}

func loginRequestLogAttrs(req limbgo.LoginRequest) []any {
	return []any{
		"player", req.Username,
		"claimed_uuid", req.ClaimedUUID,
		"remote_ip", remoteIP(req.RemoteAddr),
		"requested_host", req.RequestedHost,
		"protocol", req.ProtocolVersion,
	}
}

func loginPolicyLogAttrs(policy loginPolicyResponse) []any {
	attrs := []any{
		"mode", policy.LoginMode,
		"reason", policy.Reason,
		"premium_profile_present", policy.PremiumProfile != nil,
	}
	if policy.PremiumProfile != nil {
		attrs = append(attrs,
			"premium_uuid", policy.PremiumProfile.UUID,
			"premium_name", policy.PremiumProfile.Name,
			"premium_source", policy.PremiumProfile.Source,
			"premium_verified", policy.PremiumProfile.Verified,
			"premium_properties", len(policy.PremiumProfile.Properties),
		)
	}
	return attrs
}

func sessionProofLogAttrs(proof limbgo.SessionProof) []any {
	return []any{
		"player", proof.Username,
		"server_id", proof.ServerID,
		"remote_ip", proof.RemoteIP,
		"requested_host", proof.RequestedHost,
		"protocol", proof.ProtocolVersion,
	}
}

func verifiedProfileLogAttrs(profile limbgo.VerifiedProfile) []any {
	return []any{
		"verified_uuid", profile.UUID,
		"verified_name", profile.Name,
		"verified_source", profile.Source,
		"verified", profile.Verified,
		"verified_properties", len(profile.Properties),
	}
}

func playerLogAttrs(player limbgo.Player) []any {
	return []any{
		"player", player.Name,
		"uuid", player.UUID,
		"login_mode", player.LoginMode,
		"auth_source", player.AuthSource,
		"verified", player.Verified,
		"remote_ip", remoteIP(player.RemoteAddr),
		"requested_host", player.RequestedHost,
		"protocol", player.ProtocolVersion,
		"profile_properties", len(player.ProfileProperties),
	}
}

func resolveResponseLogAttrs(resolved resolveResponse) []any {
	attrs := []any{
		"passport_id", resolved.Passport.ID,
		"passport_username", resolved.Passport.Username,
		"passport_kind", resolved.Passport.Kind,
		"passport_locked", resolved.Passport.Locked,
		"auth_required", resolved.Auth.Required,
		"auth_kind", resolved.Auth.Kind,
		"auth_locked", resolved.Auth.Locked,
		"auth_remembered", resolved.Auth.Remembered,
		"auth_remember_expires_at", resolved.Auth.RememberExpiresAt,
		"auth_username", resolved.Auth.Username,
		"profile_count", len(resolved.Profiles),
	}
	if resolved.Player != nil {
		attrs = append(attrs,
			"resolved_player_uuid", resolved.Player.UUID,
			"resolved_player_kind", resolved.Player.Kind,
			"resolved_protocol_name", resolved.Player.ProtocolName,
		)
	} else {
		attrs = append(attrs, "resolved_player_present", false)
	}
	return attrs
}

func coreErrorLogAttrs(err error) []any {
	attrs := []any{"err", err}
	var coreErr coreAPIError
	if errors.As(err, &coreErr) {
		attrs = append(attrs,
			"core_status", coreErr.Status,
			"core_code", coreErr.Code,
			"core_message", coreErr.Message,
		)
	}
	return attrs
}

func (p *portal) logResolvePlayerFailure(message string, stage string, player limbgo.Player, err error, extra ...any) {
	attrs := []any{"stage", stage}
	attrs = append(attrs, playerLogAttrs(player)...)
	attrs = append(attrs, coreErrorLogAttrs(err)...)
	attrs = append(attrs, extra...)
	p.logger.Warn(message, attrs...)
}

func (p *portal) logResolvePlayerSuccess(stage string, player limbgo.Player, resolved resolveResponse, extra ...any) {
	attrs := []any{"stage", stage}
	attrs = append(attrs, playerLogAttrs(player)...)
	attrs = append(attrs, resolveResponseLogAttrs(resolved)...)
	attrs = append(attrs, extra...)
	p.logger.Info("limbo player resolve success", attrs...)
}

func (p *portal) resolveLoginDecision(ctx context.Context, req limbgo.LoginRequest) (limbgo.LoginDecision, error) {
	configured := p.loginMode()
	logger := p.logger
	if logger == nil {
		logger = slog.Default()
	}
	requestAttrs := append([]any{"configured_mode", configured}, loginRequestLogAttrs(req)...)
	logger.Info("limbo login policy request", requestAttrs...)
	if configured != limbgo.LoginModeHybrid {
		attrs := append([]any{}, requestAttrs...)
		attrs = append(attrs, "mode", configured, "reason", "configured_non_hybrid")
		logger.Info("limbo login policy selected mode", attrs...)
		return limbgo.LoginDecision{Mode: configured}, nil
	}
	policy, err := p.client.resolveLoginPolicy(ctx, req)
	if err == nil {
		mode := limbgo.LoginMode(policy.LoginMode)
		switch mode {
		case limbgo.LoginModeOnline, limbgo.LoginModeOffline, limbgo.LoginModeHybrid:
			attrs := append([]any{}, requestAttrs...)
			attrs = append(attrs, loginPolicyLogAttrs(policy)...)
			logger.Info("limbo login policy selected mode", attrs...)
			return limbgo.LoginDecision{Mode: mode}, nil
		default:
			return limbgo.LoginDecision{}, fmt.Errorf("core returned unsupported login policy mode %q", policy.LoginMode)
		}
	}
	attrs := append([]any{}, requestAttrs...)
	attrs = append(attrs, coreErrorLogAttrs(err)...)
	logger.Warn("limbo login policy resolve failed", attrs...)
	return limbgo.LoginDecision{}, err
}

func (p *portal) verifySession(ctx context.Context, proof limbgo.SessionProof) (limbgo.VerifiedProfile, error) {
	requestAttrs := sessionProofLogAttrs(proof)
	p.logger.Info("limbo session verify request", requestAttrs...)
	verified, err := p.client.verifySession(ctx, proof)
	if err != nil {
		attrs := append([]any{}, requestAttrs...)
		attrs = append(attrs, coreErrorLogAttrs(err)...)
		var coreErr coreAPIError
		if errors.As(err, &coreErr) && coreErr.Status == http.StatusUnauthorized && coreErr.Code == "session.verify_failed" {
			p.logger.Warn("limbo session verify rejected by core", attrs...)
			return limbgo.VerifiedProfile{}, fmt.Errorf("%w: %s", limbgo.ErrInvalidLogin, coreErr.Message)
		}
		p.logger.Warn("limbo session verify failed", attrs...)
		return limbgo.VerifiedProfile{}, err
	}
	profile := verified.Profile
	if profile.UUID == "" || profile.Name == "" {
		attrs := append([]any{}, requestAttrs...)
		attrs = append(attrs, verifiedProfileLogAttrs(profile)...)
		p.logger.Warn("limbo session verify returned incomplete profile", attrs...)
		return limbgo.VerifiedProfile{}, fmt.Errorf("%w: Authman returned an incomplete verified profile", limbgo.ErrInvalidLogin)
	}
	p.rememberVerifiedJoin(profile, proof, verified.PassportID, verified.PassportPreexisting)
	attrs := append([]any{}, requestAttrs...)
	attrs = append(attrs, verifiedProfileLogAttrs(profile)...)
	attrs = append(attrs, "passport_id", verified.PassportID, "passport_preexisting", verified.PassportPreexisting)
	p.logger.Info("limbo session verify success", attrs...)
	return profile, nil
}

func (p *portal) resolveJoin(ctx context.Context, player limbgo.Player) (limbgo.JoinTarget, error) {
	host := requestedHost(player.RequestedHost, p.cfg.DefaultHost)
	resolved, err := p.client.resolveTarget(ctx, host, 0, remoteIP(player.RemoteAddr))
	if err != nil {
		p.logger.Warn("using fallback limbo world; target resolve failed", "host", host, "err", err)
		return limbgo.JoinTarget{World: p.fallbackWorld, Spawn: p.fallbackSpawn}, nil
	}
	p.rememberTarget(host, resolved.Target, resolved.PlayerMessages)
	if resolved.LimboBlueprint == nil || strings.TrimSpace(resolved.LimboBlueprint.ID) == "" || resolved.LimboBlueprint.Missing {
		return limbgo.JoinTarget{World: p.fallbackWorld, Spawn: p.fallbackSpawn}, nil
	}
	world, spawn, err := p.worldForBlueprint(ctx, *resolved.LimboBlueprint)
	if err != nil {
		p.logger.Warn("using fallback limbo world; blueprint load failed", "blueprint", resolved.LimboBlueprint.ID, "err", err)
		return limbgo.JoinTarget{World: p.fallbackWorld, Spawn: p.fallbackSpawn}, nil
	}
	return limbgo.JoinTarget{World: world, Spawn: spawn}, nil
}

func (p *portal) worldForBlueprint(ctx context.Context, blueprint limboBlueprintData) (limbgo.World, limbgo.SpawnTarget, error) {
	p.worldsMu.RLock()
	cached, ok := p.worlds[blueprint.ID]
	p.worldsMu.RUnlock()
	if ok && cached.sha256 == strings.TrimSpace(blueprint.SHA256) {
		return cached.world, cached.spawn, nil
	}
	full, err := p.client.fetchBlueprint(ctx, blueprint.ID)
	if err != nil {
		return nil, limbgo.SpawnTarget{}, err
	}
	raw, err := base64.StdEncoding.DecodeString(full.SchematicBase64)
	if err != nil {
		return nil, limbgo.SpawnTarget{}, fmt.Errorf("decode blueprint schematic: %w", err)
	}
	worldID := stringFromMap(full.Config, "world_id")
	if worldID == "" {
		worldID = "authman-" + full.ID
	}
	world, err := schematic.Load(bytes.NewReader(raw), schematic.Options{
		WorldID:   worldID,
		Dimension: dimensionFromMap(full.Config),
	})
	if err != nil {
		return nil, limbgo.SpawnTarget{}, err
	}
	spawn := spawnFromMap(full.Config, world.ID())
	p.worldsMu.Lock()
	p.worlds[full.ID] = cachedWorld{sha256: strings.TrimSpace(full.SHA256), world: world, spawn: spawn}
	p.worldsMu.Unlock()
	return world, spawn, nil
}

func (p *portal) status(ctx context.Context, req limbgo.StatusRequest) (limbgo.Status, error) {
	host := requestedHost(req.Address, p.cfg.DefaultHost)
	resolved, err := p.client.resolveTarget(ctx, host, 0, remoteIP(req.RemoteAddr))
	var description component.Component = &component.Text{Content: "Authman login portal"}
	if err == nil {
		p.rememberTarget(host, resolved.Target, resolved.PlayerMessages)
	}
	if err == nil && resolved.Target.MOTD != "" {
		motd := limitMiniMessageLines(resolved.Target.MOTD, 2)
		parsed, parseErr := limbgo.ParseMiniMessage(motd)
		if parseErr == nil && parsed != nil {
			description = parsed
		} else {
			p.logger.Warn("failed to parse downstream motd minimessage", "host", host, "err", parseErr)
			description = &component.Text{Content: motd}
		}
	}
	favicon := ""
	onlinePlayers := 0
	maxPlayers := 1000
	if err == nil {
		favicon = strings.TrimSpace(resolved.Target.ServerIcon)
		onlinePlayers = resolved.Target.OnlinePlayers
		if resolved.Target.MaxPlayers > 0 {
			maxPlayers = resolved.Target.MaxPlayers
		}
		if maxPlayers < onlinePlayers {
			maxPlayers = onlinePlayers
		}
	}
	return limbgo.Status{
		VersionName:         "Authman Limbo",
		Protocol:            req.Protocol,
		Description:         description,
		Favicon:             favicon,
		MaxPlayers:          maxPlayers,
		OnlinePlayers:       onlinePlayers,
		PreventsChatReports: limbgo.Bool(true),
	}, nil
}

func limitMiniMessageLines(value string, maxLines int) string {
	if value == "" || maxLines <= 0 {
		return ""
	}
	matches := miniMessageLineBreakRE.FindAllStringIndex(value, -1)
	if len(matches) < maxLines {
		return value
	}
	return value[:matches[maxLines-1][0]]
}

func (p *portal) handleJoin(ctx context.Context, session limbgo.PlayerSession, event *limbgo.JoinEvent) error {
	attrs := append([]any{"event_protocol", event.Protocol}, playerLogAttrs(event.Player)...)
	p.logger.Info("limbo join event", attrs...)
	if p.isLocked() {
		return session.SendMessage(ctx, p.messageForSession(session, "limbo.error.portal_locked", p.sessionVars(session)))
	}
	return p.showLoginDialog(ctx, session)
}

// handleChat is the universal recovery path: a player who dismissed the dialog
// (ESC) or got stranded on the waiting screen can type anything in chat to
// bring the auth dialog back.
func (p *portal) handleChat(ctx context.Context, session limbgo.PlayerSession, event *limbgo.ChatEvent) error {
	if p.isLocked() {
		return session.SendMessage(ctx, p.messageForSession(session, "limbo.error.portal_locked", p.sessionVars(session)))
	}
	if _, ok := p.authedState(session); ok {
		resolved, err := p.client.resolvePlayer(ctx, session.Player())
		if err == nil {
			p.logResolvePlayerSuccess("chat_authed", session.Player(), resolved, "decision", "route_profiles")
			return p.routeProfiles(ctx, session, resolved)
		}
		p.logResolvePlayerFailure("limbo player resolve failed; returning to login dialog", "chat_authed", session.Player(), err, "decision", "show_login_dialog")
	}
	return p.showLoginDialog(ctx, session)
}

func (p *portal) handleDialogClick(ctx context.Context, session limbgo.PlayerSession, event *limbgo.DialogClickEvent) error {
	p.logger.Info("limbo dialog event", "player", event.Player.Name, "protocol", event.Protocol, "id", event.ID, "payload_bytes", len(event.Payload))
	switch event.ID {
	case "authman:login_submit", "authman:register_submit", "authman:profile_create_submit", "authman:profile_select_submit", "authman:open_screen":
	default:
		return p.showLoginDialog(ctx, session)
	}
	values := map[string]string{}
	if len(event.Payload) > 0 {
		parsed, err := parseDialogStringPayload(event.Payload)
		if err != nil {
			p.logger.Warn("failed to parse dialog payload", "player", event.Player.Name, "err", err)
			errorText := p.rawMessageForSession(session, "limbo.error.dialog_payload")
			if event.ID == "authman:register_submit" {
				return p.showRegisterDialogMessage(ctx, session, errorText)
			}
			return p.showLoginDialogMessage(ctx, session, errorText)
		}
		values = parsed
	}
	switch event.ID {
	case "authman:register_submit":
		doc := p.dialogDocForSession(session, playermsg.ScreenRegister)
		return p.registerAndTransfer(ctx, session,
			strings.TrimSpace(values[roleKeyOr(doc, playermsg.RolePassword, "password")]),
			strings.TrimSpace(values[roleKeyOr(doc, playermsg.RoleConfirm, "confirm_password")]))
	case "authman:profile_create_submit":
		doc := p.dialogDocForSession(session, playermsg.ScreenProfileCreate)
		return p.handleProfileCreateSubmit(ctx, session, strings.TrimSpace(values[roleKeyOr(doc, playermsg.RoleProfileName, "profile_name")]))
	case "authman:profile_select_submit":
		doc := p.dialogDocForSession(session, playermsg.ScreenProfileSelect)
		return p.handleProfileSelectSubmit(ctx, session, strings.TrimSpace(values[roleKeyOr(doc, playermsg.RoleProfileChoice, "profile_choice")]))
	case "authman:open_screen":
		return p.handleOpenScreen(ctx, session, strings.TrimSpace(values["screen"]))
	default:
		doc := p.dialogDocForSession(session, playermsg.ScreenLogin)
		return p.authenticateAndTransfer(ctx, session, strings.TrimSpace(values[roleKeyOr(doc, playermsg.RolePassword, "password")]))
	}
}

func roleKeyOr(doc playermsg.DialogDoc, role string, fallback string) string {
	if key := doc.RoleKey(role); key != "" {
		return key
	}
	return fallback
}

// sessionVars builds the sanitized placeholder values shared by all messages
// rendered for one player session.
func (p *portal) sessionVars(session limbgo.PlayerSession) map[string]string {
	player := session.Player()
	host := requestedHost(player.RequestedHost, p.cfg.DefaultHost)
	return map[string]string{
		"player": player.Name,
		"server": p.targetName(host),
	}
}

// dialogExtras carries runtime data for the profile dialog screens: the
// passport's profiles (for the profile_choice option input), a prefill for the
// profile name input, and whether profile creation is still allowed.
type dialogExtras struct {
	profiles    []profileSummary
	prefillName string
	canCreate   bool
}

// buildAuthDialog renders the configured free-form dialog document for one
// screen and runtime state into a limbgo dialog payload. Every element class
// (body, inputs, buttons) honours the same visibility conditions; functional
// behaviour comes from role bindings rather than fixed slots.
func (p *portal) buildAuthDialog(session limbgo.PlayerSession, screen string, st playermsg.DialogState, errorText string, vars map[string]string, extras *dialogExtras) dialog.Raw {
	doc := p.dialogDocForSession(session, screen)
	render := func(text string) component.Component {
		if strings.Contains(text, "{error}") {
			text = playermsg.SubstituteRaw(text, map[string]string{"error": errorText})
		}
		return playermsg.RenderComponent(text, vars)
	}

	body := []dialog.Raw(nil)
	for _, el := range doc.Body {
		if !playermsg.VisibleWhen(el.When, st) {
			continue
		}
		switch el.Kind {
		case playermsg.BodyItem:
			item := dialog.Raw{"id": strings.TrimSpace(el.Item)}
			if el.Count > 1 {
				item["count"] = el.Count
			}
			var description any
			if strings.TrimSpace(el.Description) != "" {
				description = render(el.Description)
			}
			showTooltip := el.ShowTooltip
			if showTooltip == nil {
				showTooltip = dialog.Bool(true) // vanilla default
			}
			// Vanilla's ItemBody codec only accepts 1..256; clamp stored
			// out-of-range values instead of producing an undecodable packet.
			body = append(body, dialog.ItemWithDescription(item, description, dialog.Bool(el.ShowDecorations), showTooltip, clampDimension(el.Width, 256), clampDimension(el.Height, 256)))
		default:
			body = append(body, dialog.PlainMessage(render(el.Text), el.Width))
		}
	}

	inputs := []dialog.Raw(nil)
	for _, in := range doc.Inputs {
		if !playermsg.VisibleWhen(in.When, st) {
			continue
		}
		label := render(in.Label)
		if in.Role == playermsg.RoleProfileChoice && extras != nil {
			options := make([]dialog.Option, 0, len(extras.profiles))
			for _, profile := range extras.profiles {
				options = append(options, dialog.Option{ID: profile.ID, Display: &component.Text{Content: profile.ProtocolName}, Initial: profile.Primary})
			}
			inputs = append(inputs, dialog.SingleOptionInputWithOptions(in.Key, label, options, dialog.SingleOptionInputOptions{
				Width:        in.Width,
				LabelVisible: in.LabelVisible,
			}))
			continue
		}
		if in.Role == playermsg.RoleProfileName && extras != nil && strings.TrimSpace(in.Initial) == "" {
			in.Initial = extras.prefillName
		}
		switch in.Kind {
		case playermsg.InputBoolean:
			inputs = append(inputs, dialog.BooleanInput(in.Key, label, in.InitialBool, in.OnTrue, in.OnFalse))
		case playermsg.InputOption:
			options := make([]dialog.Option, 0, len(in.Options))
			for _, opt := range in.Options {
				options = append(options, dialog.Option{ID: opt.ID, Display: render(opt.Display), Initial: opt.Initial})
			}
			inputs = append(inputs, dialog.SingleOptionInputWithOptions(in.Key, label, options, dialog.SingleOptionInputOptions{
				Width:        in.Width,
				LabelVisible: in.LabelVisible,
			}))
		case playermsg.InputRange:
			inputs = append(inputs, dialog.NumberRangeInput(in.Key, label, dialog.NumberRangeOptions{
				Start:       in.Start,
				End:         in.End,
				Initial:     in.InitialNum,
				Step:        in.Step,
				Width:       in.Width,
				LabelFormat: in.LabelFormat,
			}))
		default:
			inputs = append(inputs, dialog.TextInput(in.Key, label, dialog.TextInputOptions{
				Initial:        in.Initial,
				MaxLength:      in.MaxLength,
				Width:          in.Width,
				LabelVisible:   in.LabelVisible,
				Multiline:      in.Multiline,
				MultilineLines: in.MultilineLines,
			}))
		}
	}

	buttons := []dialog.ActionButton(nil)
	for _, btn := range doc.Buttons {
		if !playermsg.VisibleWhen(btn.When, st) {
			continue
		}
		var action dialog.Raw
		switch btn.Action.Kind {
		case playermsg.ActionOpenURL:
			action = dialog.OpenURL(strings.TrimSpace(btn.Action.URL))
		case playermsg.ActionCopyToClipboard:
			action = dialog.CopyToClipboard(btn.Action.Value)
		case playermsg.ActionOpenScreen:
			if btn.Action.Screen == playermsg.ScreenProfileCreate && (extras == nil || !extras.canCreate) {
				continue
			}
			action = dialog.DynamicCustom("authman:open_screen", dialog.Raw{"screen": btn.Action.Screen})
		default:
			action = dialog.DynamicCustom("authman:"+screen+"_submit", dialog.Raw{"screen": screen})
		}
		button := dialog.ActionButton{Label: render(btn.Label), Width: btn.Width, Action: action}
		if strings.TrimSpace(btn.Tooltip) != "" {
			button.Tooltip = render(btn.Tooltip)
		}
		buttons = append(buttons, button)
	}

	if len(buttons) == 0 {
		// Defensive: a stored doc whose buttons are all condition-hidden must
		// never produce an empty multi_action (undecodable client-side).
		buttons = append(buttons, dialog.ActionButton{
			Label:  &component.Text{Content: "Continue"},
			Action: dialog.DynamicCustom("authman:"+screen+"_submit", dialog.Raw{"screen": screen}),
		})
	}

	afterAction := dialog.AfterActionWaitForResponse
	pause := doc.Pause
	if doc.AfterAction == playermsg.AfterNone {
		afterAction = dialog.AfterActionNone
		// Vanilla rejects pause=true with a non-unpausing after_action.
		pause = false
	}
	common := dialog.Common{
		Title:              render(doc.Title),
		Body:               body,
		Inputs:             inputs,
		CanCloseWithEscape: dialog.Bool(doc.CanCloseWithEscape),
		Pause:              dialog.Bool(pause),
		AfterAction:        afterAction,
	}
	if strings.TrimSpace(doc.ExternalTitle) != "" {
		common.ExternalTitle = render(doc.ExternalTitle)
	}
	if len(buttons) == 1 {
		return dialog.Notice(common, buttons[0])
	}
	return dialog.MultiAction(common, buttons, doc.Columns)
}

func clampDimension(value, max int) int {
	if value > max {
		return max
	}
	if value < 0 {
		return 0
	}
	return value
}

func (p *portal) showLoginDialog(ctx context.Context, session limbgo.PlayerSession) error {
	return p.showLoginDialogMessage(ctx, session, "")
}

func shouldSkipLoginDialog(resolved resolveResponse, errorText string, premiumPassportPreexisting bool) (bool, string) {
	if strings.TrimSpace(errorText) != "" || resolved.Auth.Required || resolved.Auth.Locked || strings.TrimSpace(resolved.Passport.ID) == "" {
		return false, ""
	}
	if resolved.Auth.Remembered {
		return true, "remembered_auth"
	}
	if premiumPassportPreexisting && resolved.Passport.Kind == "premium" && resolved.Auth.Kind == "premium" {
		return true, "premium_passport_preexisting"
	}
	return false, ""
}

func shouldShowRegisterForResolveNotFound(player limbgo.Player) bool {
	return player.LoginMode == limbgo.LoginModeOffline || !player.Verified
}

func (p *portal) showLoginDialogMessage(ctx context.Context, session limbgo.PlayerSession, errorText string) error {
	p.ensureSessionTarget(ctx, session)
	vars := p.sessionVars(session)
	if !session.Capabilities().Dialog {
		return session.Disconnect(ctx, p.messageForSession(session, "limbo.kick.client_too_old", vars))
	}
	player := session.Player()
	resolved, err, cachedResolve := p.consumePreJoinResolve(player)
	if !cachedResolve {
		resolved, err = p.client.resolvePlayer(ctx, player)
	}
	if err != nil {
		var coreErr coreAPIError
		if errors.As(err, &coreErr) && coreErr.Status == http.StatusNotFound && shouldShowRegisterForResolveNotFound(player) {
			p.logResolvePlayerFailure("limbo player resolve returned not found; showing register dialog", "login_dialog", player, err, "decision", "show_register_dialog", "has_error", strings.TrimSpace(errorText) != "")
			return p.showRegisterDialog(ctx, session)
		}
		p.logResolvePlayerFailure("limbo player resolve failed; showing resolve error", "login_dialog", player, err, "decision", "send_resolve_failed", "has_error", strings.TrimSpace(errorText) != "")
		return session.SendMessage(ctx, p.messageForSession(session, "limbo.error.resolve_failed", vars))
	}
	if cachedResolve {
		p.logger.Debug("using configuration-stage player resolve", playerLogAttrs(player)...)
	}
	premiumPassportPreexisting := false
	var verifiedJoinPassportID string
	if player.Verified {
		if verifiedJoin, ok := p.consumeVerifiedJoin(player); ok {
			premiumPassportPreexisting = verifiedJoin.passportPreexisting
			verifiedJoinPassportID = verifiedJoin.passportID
		}
	}
	if skip, reason := shouldSkipLoginDialog(resolved, errorText, premiumPassportPreexisting); skip {
		p.logResolvePlayerSuccess("login_dialog", player, resolved, "decision", "skip_login_dialog_"+reason, "verified_join_passport_id", verifiedJoinPassportID, "verified_join_preexisting", premiumPassportPreexisting)
		p.markAuthed(session, resolved.Passport.ID, resolved.Auth.Username)
		return p.routeProfiles(ctx, session, resolved)
	}
	p.logResolvePlayerSuccess("login_dialog", player, resolved, "decision", "show_login_dialog", "has_error", strings.TrimSpace(errorText) != "", "verified_join_passport_id", verifiedJoinPassportID, "verified_join_preexisting", premiumPassportPreexisting)
	return session.ShowDialog(ctx, p.buildAuthDialog(session, playermsg.ScreenLogin, playermsg.DialogState{
		AuthRequired: resolved.Auth.Required,
		Verified:     player.Verified,
		HasError:     strings.TrimSpace(errorText) != "",
	}, errorText, vars, nil))
}

func (p *portal) showRegisterDialog(ctx context.Context, session limbgo.PlayerSession) error {
	return p.showRegisterDialogMessage(ctx, session, "")
}

func (p *portal) showRegisterDialogMessage(ctx context.Context, session limbgo.PlayerSession, errorText string) error {
	p.ensureSessionTarget(ctx, session)
	vars := p.sessionVars(session)
	if !session.Capabilities().Dialog {
		return session.Disconnect(ctx, p.messageForSession(session, "limbo.kick.client_too_old", vars))
	}
	return session.ShowDialog(ctx, p.buildAuthDialog(session, playermsg.ScreenRegister, playermsg.DialogState{
		AuthRequired: true,
		HasError:     strings.TrimSpace(errorText) != "",
	}, errorText, vars, nil))
}

func (p *portal) authenticateAndTransfer(ctx context.Context, session limbgo.PlayerSession, password string) error {
	player := session.Player()
	resolved, err := p.client.resolvePlayer(ctx, player)
	if err != nil {
		p.logResolvePlayerFailure("limbo player resolve failed during login submit", "login_submit", player, err, "decision", "show_resolve_failed")
		// Re-present the dialog so wait_for_response clients are not stranded
		// on the waiting screen; showLoginDialogMessage degrades to chat if
		// resolve keeps failing.
		return p.showLoginDialogMessage(ctx, session, p.rawMessageForSession(session, "limbo.error.resolve_failed"))
	}
	p.logResolvePlayerSuccess("login_submit", player, resolved, "decision", "check_auth")
	if resolved.Auth.Required {
		if strings.TrimSpace(password) == "" {
			p.logger.Info("limbo offline auth missing password", append(playerLogAttrs(player), "auth_username", resolved.Auth.Username, "passport_id", resolved.Passport.ID)...)
			return p.showLoginDialogMessage(ctx, session, p.rawMessageForSession(session, "limbo.error.password_required"))
		}
		if err := p.client.authenticate(ctx, resolved.Auth.Username, password, remoteIP(player.RemoteAddr)); err != nil {
			attrs := append(playerLogAttrs(player), "auth_username", resolved.Auth.Username, "passport_id", resolved.Passport.ID)
			attrs = append(attrs, coreErrorLogAttrs(err)...)
			p.logger.Warn("limbo offline auth failed", attrs...)
			return p.showLoginDialogMessage(ctx, session, p.rawMessageForSession(session, "limbo.error.invalid_password"))
		}
		p.logger.Info("limbo offline auth success", append(playerLogAttrs(player), "auth_username", resolved.Auth.Username, "passport_id", resolved.Passport.ID)...)
	} else if !resolved.Auth.Remembered && !resolved.Auth.Locked {
		if err := p.client.rememberAuth(ctx, resolved.Passport.ID, remoteIP(player.RemoteAddr), "login_dialog_confirm"); err != nil {
			attrs := append(playerLogAttrs(player), "auth_username", resolved.Auth.Username, "passport_id", resolved.Passport.ID)
			attrs = append(attrs, coreErrorLogAttrs(err)...)
			p.logger.Warn("limbo auth cache remember failed", attrs...)
		} else {
			p.logger.Info("limbo auth cache remembered", append(playerLogAttrs(player), "auth_username", resolved.Auth.Username, "passport_id", resolved.Passport.ID)...)
		}
	}
	p.markAuthed(session, resolved.Passport.ID, resolved.Auth.Username)
	return p.routeProfiles(ctx, session, resolved)
}

func (p *portal) registerAndTransfer(ctx context.Context, session limbgo.PlayerSession, password string, confirmPassword string) error {
	if strings.TrimSpace(password) == "" || password != confirmPassword {
		return p.showRegisterDialogMessage(ctx, session, p.rawMessageForSession(session, "limbo.error.passwords_mismatch"))
	}
	player := session.Player()
	resolved, err := p.client.registerOffline(ctx, player.Name, password, player.RequestedHost, remoteIP(player.RemoteAddr))
	if err != nil {
		attrs := playerLogAttrs(player)
		attrs = append(attrs, coreErrorLogAttrs(err)...)
		p.logger.Warn("offline registration failed", attrs...)
		return p.showRegisterDialogMessage(ctx, session, p.rawMessageForSession(session, "limbo.error.register_failed"))
	}
	p.logResolvePlayerSuccess("register_submit", player, resolved, "decision", "route_profiles")
	p.markAuthed(session, resolved.Passport.ID, resolved.Auth.Username)
	return p.routeProfiles(ctx, session, resolved)
}

// showAuthDialogError re-presents the dialog for the given screen with an
// error line so the player can retry instead of being left without a dialog.
func (p *portal) showAuthDialogError(ctx context.Context, session limbgo.PlayerSession, screen string, errorText string) error {
	switch screen {
	case playermsg.ScreenRegister:
		return p.showRegisterDialogMessage(ctx, session, errorText)
	case playermsg.ScreenProfileCreate, playermsg.ScreenProfileSelect:
		resolved, err := p.client.resolvePlayer(ctx, session.Player())
		if err != nil {
			p.logResolvePlayerFailure("limbo player resolve failed while showing auth dialog error", "auth_dialog_error", session.Player(), err, "screen", screen, "decision", "show_login_dialog")
			return p.showLoginDialogMessage(ctx, session, p.rawMessageForSession(session, "limbo.error.resolve_failed"))
		}
		p.logResolvePlayerSuccess("auth_dialog_error", session.Player(), resolved, "screen", screen, "decision", "show_profile_dialog")
		if screen == playermsg.ScreenProfileCreate {
			return p.showProfileCreateDialog(ctx, session, resolved, errorText)
		}
		return p.showProfileSelectDialog(ctx, session, resolved, errorText)
	default:
		return p.showLoginDialogMessage(ctx, session, errorText)
	}
}

// routeProfiles is the post-auth hub: with no profiles the player first
// creates one, exactly one profile transfers immediately, and multiple
// profiles require an explicit manager selection.
func (p *portal) routeProfiles(ctx context.Context, session limbgo.PlayerSession, resolved resolveResponse) error {
	switch {
	case len(resolved.Profiles) == 0:
		return p.showProfileCreateDialog(ctx, session, resolved, "")
	case len(resolved.Profiles) == 1:
		return p.transferProfile(ctx, session, playermsg.ScreenProfileSelect, resolved.Profiles[0])
	default:
		return p.showProfileSelectDialog(ctx, session, resolved, "")
	}
}

// profileVars builds placeholder values for the profile dialog screens.
func (p *portal) profileVars(session limbgo.PlayerSession, resolved resolveResponse) map[string]string {
	vars := p.sessionVars(session)
	vars["count"] = strconv.Itoa(len(resolved.Profiles))
	vars["max"] = strconv.Itoa(resolved.ProfilePolicy.MaxProfiles)
	if name := strings.TrimSpace(resolved.Passport.Username); name != "" {
		vars["player"] = name
	}
	return vars
}

func (p *portal) showProfileCreateDialog(ctx context.Context, session limbgo.PlayerSession, resolved resolveResponse, errorText string) error {
	p.ensureSessionTarget(ctx, session)
	if !session.Capabilities().Dialog {
		return session.Disconnect(ctx, p.messageForSession(session, "limbo.kick.client_too_old", p.sessionVars(session)))
	}
	return session.ShowDialog(ctx, p.buildAuthDialog(session, playermsg.ScreenProfileCreate, playermsg.DialogState{
		AuthRequired: true,
		HasError:     strings.TrimSpace(errorText) != "",
	}, errorText, p.profileVars(session, resolved), &dialogExtras{
		prefillName: strings.TrimSpace(resolved.Passport.Username),
		canCreate:   resolved.ProfilePolicy.CanCreate,
		profiles:    resolved.Profiles,
	}))
}

func (p *portal) showProfileSelectDialog(ctx context.Context, session limbgo.PlayerSession, resolved resolveResponse, errorText string) error {
	p.ensureSessionTarget(ctx, session)
	if !session.Capabilities().Dialog {
		return session.Disconnect(ctx, p.messageForSession(session, "limbo.kick.client_too_old", p.sessionVars(session)))
	}
	return session.ShowDialog(ctx, p.buildAuthDialog(session, playermsg.ScreenProfileSelect, playermsg.DialogState{
		AuthRequired: true,
		HasError:     strings.TrimSpace(errorText) != "",
	}, errorText, p.profileVars(session, resolved), &dialogExtras{
		canCreate: resolved.ProfilePolicy.CanCreate,
		profiles:  resolved.Profiles,
	}))
}

// requireAuthedResolve guards the profile dialog submits: the session must
// have completed authentication in this connection.
func (p *portal) requireAuthedResolve(ctx context.Context, session limbgo.PlayerSession) (resolveResponse, authedSession, bool, error) {
	st, ok := p.authedState(session)
	if !ok {
		p.logger.Warn("profile dialog submit without authed session", append(playerLogAttrs(session.Player()), "decision", "show_login_dialog")...)
		err := p.showLoginDialog(ctx, session)
		return resolveResponse{}, authedSession{}, false, err
	}
	resolved, err := p.client.resolvePlayer(ctx, session.Player())
	if err != nil {
		p.logResolvePlayerFailure("profile dialog resolve failed", "profile_submit", session.Player(), err, "decision", "show_resolve_failed")
		return resolveResponse{}, authedSession{}, false, p.showLoginDialogMessage(ctx, session, p.rawMessageForSession(session, "limbo.error.resolve_failed"))
	}
	p.logResolvePlayerSuccess("profile_submit", session.Player(), resolved, "decision", "continue_profile_action")
	// Defend against any drift between the authenticated passport and the one
	// a re-resolve by login name would return (offline/premium name collision).
	if st.passportID != "" && resolved.Passport.ID != "" && st.passportID != resolved.Passport.ID {
		p.logger.Warn("profile dialog passport drift", append(playerLogAttrs(session.Player()), "authed_passport_id", st.passportID, "resolved_passport_id", resolved.Passport.ID, "decision", "clear_auth_and_show_login")...)
		p.clearAuthed(session)
		return resolveResponse{}, authedSession{}, false, p.showLoginDialog(ctx, session)
	}
	return resolved, st, true, nil
}

func (p *portal) handleProfileCreateSubmit(ctx context.Context, session limbgo.PlayerSession, profileName string) error {
	resolved, st, ok, err := p.requireAuthedResolve(ctx, session)
	if !ok {
		return err
	}
	created, err := p.client.createProfile(ctx, st.passportID, st.username, profileName, remoteIP(session.Player().RemoteAddr))
	if err != nil {
		var coreErr coreAPIError
		errorKey := "limbo.error.profile_create_failed"
		if errors.As(err, &coreErr) {
			switch coreErr.Code {
			case "profile.invalid_name":
				errorKey = "limbo.error.profile_name_invalid"
			case "profile.name_taken":
				errorKey = "limbo.error.profile_name_taken"
			case "profile.limit_reached":
				errorKey = "limbo.error.profile_limit_reached"
			}
		}
		errorText := playermsg.Substitute(p.rawMessageForSession(session, errorKey), p.profileVars(session, resolved))
		return p.showProfileCreateDialog(ctx, session, resolved, errorText)
	}
	if created.Player == nil {
		return p.showProfileCreateDialog(ctx, session, created, p.rawMessageForSession(session, "limbo.error.profile_create_failed"))
	}
	return p.routeProfiles(ctx, session, created)
}

func (p *portal) handleProfileSelectSubmit(ctx context.Context, session limbgo.PlayerSession, choice string) error {
	resolved, _, ok, err := p.requireAuthedResolve(ctx, session)
	if !ok {
		return err
	}
	for _, profile := range resolved.Profiles {
		if profile.ID == choice {
			return p.transferProfile(ctx, session, playermsg.ScreenProfileSelect, profile)
		}
	}
	return p.showProfileSelectDialog(ctx, session, resolved, p.rawMessageForSession(session, "limbo.error.profile_selection_invalid"))
}

func (p *portal) handleOpenScreen(ctx context.Context, session limbgo.PlayerSession, screen string) error {
	resolved, _, ok, err := p.requireAuthedResolve(ctx, session)
	if !ok {
		return err
	}
	switch screen {
	case playermsg.ScreenProfileCreate:
		return p.showProfileCreateDialog(ctx, session, resolved, "")
	case playermsg.ScreenProfileSelect:
		return p.showProfileSelectDialog(ctx, session, resolved, "")
	default:
		return p.routeProfiles(ctx, session, resolved)
	}
}

// transferProfile issues a transfer grant for one explicit profile and sends
// the player to the resolved downstream target.
func (p *portal) transferProfile(ctx context.Context, session limbgo.PlayerSession, screen string, profile profileSummary) error {
	player := session.Player()
	host := requestedHost(player.RequestedHost, p.cfg.DefaultHost)
	vars := p.sessionVars(session)
	playerIP := remoteIP(player.RemoteAddr)
	resolvedTarget, err := p.client.resolveTarget(ctx, host, player.ProtocolVersion, playerIP)
	if err != nil {
		return p.showAuthDialogError(ctx, session, screen, p.rawMessageForSession(session, "limbo.error.target_failed"))
	}
	target := resolvedTarget.Target
	p.rememberTarget(host, target, resolvedTarget.PlayerMessages)
	if name := strings.TrimSpace(target.DisplayName); name != "" {
		vars["server"] = name
	} else if target.ServerID != "" {
		vars["server"] = target.ServerID
	}
	passportID := ""
	if authed, ok := p.authedState(session); ok {
		passportID = authed.passportID
	}
	grant, err := p.client.createGrant(ctx, passportID, profile.ID, profile.ProtocolName, target.ServerID, host, p.sourceID(), playerIP, player.ProtocolVersion)
	if err != nil {
		return p.showAuthDialogError(ctx, session, screen, p.rawMessageForSession(session, "limbo.error.grant_failed"))
	}
	caps := session.Capabilities()
	if !caps.StoreCookie || !caps.Transfer {
		if caps.Disconnect {
			return session.Disconnect(ctx, p.messageForSession(session, "limbo.kick.transfer_unsupported", vars))
		}
		return session.SendMessage(ctx, p.messageForSession(session, "limbo.kick.transfer_unsupported", vars))
	}
	_ = session.ClearDialog(ctx)
	if caps.ActionBar {
		_ = session.SendActionBar(ctx, p.messageForSession(session, "limbo.success.actionbar", vars))
	}
	if caps.Title {
		_ = session.ShowTitle(ctx, limbgo.Title{
			Title:    p.messageForSession(session, "limbo.success.title", vars),
			Subtitle: p.messageForSession(session, "limbo.success.subtitle", vars),
			Times:    limbgo.TitleTimesTicks(5, 30, 5),
		})
	}
	if err := session.StoreCookie(ctx, p.transferCookieKey(), []byte(grant.Token)); err != nil {
		return err
	}
	if err := session.Transfer(ctx, grant.Target.TransferHost, grant.Target.TransferPort); err != nil {
		return err
	}
	p.clearAuthed(session)
	return nil
}

func (p *portal) sourceID() string {
	if strings.TrimSpace(p.cfg.SourceID) != "" {
		return strings.TrimSpace(p.cfg.SourceID)
	}
	p.msgMu.RLock()
	nodeID := strings.TrimSpace(p.nodeID)
	p.msgMu.RUnlock()
	if nodeID != "" {
		return nodeID
	}
	return strings.TrimSpace(p.cfg.NodeName)
}

func (p *portal) transferCookieKey() string {
	p.msgMu.RLock()
	key := strings.TrimSpace(stringFromMap(p.runtime, "transfer_cookie_key"))
	p.msgMu.RUnlock()
	if key != "" {
		return key
	}
	return "authman:transfer_grant"
}

func requestedHost(value, fallback string) string {
	if host := canonicalRequestedHost(value); host != "" {
		return host
	}
	return canonicalRequestedHost(fallback)
}

func dimensionFromMap(config map[string]any) limbgo.Dimension {
	switch strings.ToLower(strings.TrimSpace(stringFromMap(config, "dimension"))) {
	case "nether":
		return limbgo.DimensionPreset(limbgo.DimensionNether, 0)
	case "end":
		return limbgo.DimensionPreset(limbgo.DimensionEnd, 0)
	default:
		return limbgo.DimensionPreset(limbgo.DimensionOverworld, 0)
	}
}

func spawnFromMap(config map[string]any, worldID string) limbgo.SpawnTarget {
	spawn := map[string]any{}
	if raw, ok := config["spawn"].(map[string]any); ok {
		spawn = raw
	}
	return limbgo.SpawnTarget{
		World:    worldID,
		Position: limbgo.Vec3{X: floatFromMap(spawn, "x", 0), Y: floatFromMap(spawn, "y", 65), Z: floatFromMap(spawn, "z", 0)},
		Rotation: limbgo.Rotation{Yaw: float32(floatFromMap(spawn, "yaw", 0)), Pitch: float32(floatFromMap(spawn, "pitch", 0))},
		GameMode: limbgo.GameModeAdventure,
	}
}

func floatFromMap(input map[string]any, key string, fallback float64) float64 {
	switch typed := input[key].(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case json.Number:
		if parsed, err := typed.Float64(); err == nil {
			return parsed
		}
	case string:
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64); err == nil {
			return parsed
		}
	}
	return fallback
}

func validateConfig(cfg config) error {
	if strings.TrimSpace(cfg.CoreURL) == "" {
		return errors.New("AUTHMAN_CORE_URL is required")
	}
	if strings.TrimSpace(cfg.NodeToken) == "" {
		return errors.New("AUTHMAN_NODE_TOKEN is required")
	}
	switch strings.ToLower(strings.TrimSpace(cfg.LoginMode)) {
	case "", string(limbgo.LoginModeHybrid), string(limbgo.LoginModeOffline), string(limbgo.LoginModeOnline):
	default:
		return fmt.Errorf("unsupported AUTHMAN_LIMBO_LOGIN_MODE %q", cfg.LoginMode)
	}
	return nil
}

func getenv(key, fallback string) string {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	return value
}

func getenvInt64(key string, fallback int64) int64 {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func splitCSV(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		clean := strings.TrimSpace(part)
		if clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func parseLogLevel(value string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func stringFromMap(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	switch value := values[key].(type) {
	case string:
		return value
	default:
		return ""
	}
}

func parseDialogStringPayload(payload []byte) (map[string]string, error) {
	reader := bytes.NewReader(payload)
	tag, err := reader.ReadByte()
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	if err := readNBTAnonymousPayload(reader, tag, "", values); err != nil {
		return nil, err
	}
	return values, nil
}

func readNBTAnonymousPayload(r *bytes.Reader, tag byte, name string, values map[string]string) error {
	switch tag {
	case 0:
		return nil
	case 1:
		value, err := r.ReadByte()
		if err != nil {
			return err
		}
		if name != "" {
			if value != 0 {
				values[name] = "true"
			} else {
				values[name] = "false"
			}
		}
		return nil
	case 2:
		raw, err := readN(r, 2)
		if err != nil {
			return err
		}
		if name != "" {
			values[name] = strconv.FormatInt(int64(int16(binary.BigEndian.Uint16(raw))), 10)
		}
		return nil
	case 3:
		raw, err := readN(r, 4)
		if err != nil {
			return err
		}
		if name != "" {
			values[name] = strconv.FormatInt(int64(int32(binary.BigEndian.Uint32(raw))), 10)
		}
		return nil
	case 4:
		raw, err := readN(r, 8)
		if err != nil {
			return err
		}
		if name != "" {
			values[name] = strconv.FormatInt(int64(binary.BigEndian.Uint64(raw)), 10)
		}
		return nil
	case 5:
		raw, err := readN(r, 4)
		if err != nil {
			return err
		}
		if name != "" {
			values[name] = strconv.FormatFloat(float64(math.Float32frombits(binary.BigEndian.Uint32(raw))), 'f', -1, 32)
		}
		return nil
	case 6:
		raw, err := readN(r, 8)
		if err != nil {
			return err
		}
		if name != "" {
			values[name] = strconv.FormatFloat(math.Float64frombits(binary.BigEndian.Uint64(raw)), 'f', -1, 64)
		}
		return nil
	case 7:
		n, err := readNBTInt(r)
		if err != nil {
			return err
		}
		_, err = readN(r, n)
		return err
	case 8:
		value, err := readNBTString(r)
		if err != nil {
			return err
		}
		if name != "" {
			values[name] = value
		}
		return nil
	case 9:
		childTag, err := r.ReadByte()
		if err != nil {
			return err
		}
		n, err := readNBTInt(r)
		if err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			if err := readNBTAnonymousPayload(r, childTag, name, values); err != nil {
				return err
			}
		}
		return nil
	case 10:
		for {
			childTag, err := r.ReadByte()
			if err != nil {
				return err
			}
			if childTag == 0 {
				return nil
			}
			childName, err := readNBTString(r)
			if err != nil {
				return err
			}
			if err := readNBTAnonymousPayload(r, childTag, childName, values); err != nil {
				return err
			}
		}
	case 11:
		n, err := readNBTInt(r)
		if err != nil {
			return err
		}
		_, err = readN(r, n*4)
		return err
	case 12:
		n, err := readNBTInt(r)
		if err != nil {
			return err
		}
		_, err = readN(r, n*8)
		return err
	default:
		return fmt.Errorf("unsupported nbt tag %d", tag)
	}
}

func readNBTString(r *bytes.Reader) (string, error) {
	sizeRaw, err := readN(r, 2)
	if err != nil {
		return "", err
	}
	size := int(binary.BigEndian.Uint16(sizeRaw))
	raw, err := readN(r, size)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func readNBTInt(r *bytes.Reader) (int, error) {
	raw, err := readN(r, 4)
	if err != nil {
		return 0, err
	}
	value := int(int32(binary.BigEndian.Uint32(raw)))
	if value < 0 {
		return 0, fmt.Errorf("negative nbt length %d", value)
	}
	return value, nil
}

func readN(r *bytes.Reader, n int) ([]byte, error) {
	if n < 0 {
		return nil, fmt.Errorf("negative read length %d", n)
	}
	if r.Len() < n {
		return nil, io.ErrUnexpectedEOF
	}
	out := make([]byte, n)
	_, err := io.ReadFull(r, out)
	return out, err
}

func fatal(err error) {
	_, _ = fmt.Fprintf(os.Stderr, "authman-limbo: %v\n", err)
	os.Exit(1)
}

type coreClient struct {
	cfg    config
	client *http.Client
	wan    *publicip.Discoverer
}

func newCoreClient(cfg config) *coreClient {
	return &coreClient{
		cfg:    cfg,
		client: &http.Client{Timeout: 8 * time.Second},
		wan:    publicip.New(nil),
	}
}

type heartbeatResponse struct {
	Node struct {
		ID string `json:"id"`
	} `json:"node"`
	RuntimeConfig  map[string]any        `json:"runtime_config"`
	PlayerMessages playerMessagesPayload `json:"player_messages"`
	ProtocolPack   protocolPackSync      `json:"protocol_pack"`
}

type protocolPackSync struct {
	Source       string           `json:"source"`
	Configured   protocolPackInfo `json:"configured"`
	DownloadPath string           `json:"download_path"`
}

type protocolPackInfo struct {
	Name              string   `json:"name"`
	Version           string   `json:"version"`
	SHA256            string   `json:"sha256"`
	Protocols         []int32  `json:"protocols"`
	MinecraftVersions []string `json:"minecraft_versions"`
	LastError         string   `json:"last_error,omitempty"`
}

func protocolPackReportChanged(before, after protocolPackInfo) bool {
	return before.SHA256 != after.SHA256 || before.Version != after.Version || before.LastError != after.LastError
}

type playerMessagesPayload struct {
	Messages map[string]string              `json:"messages"`
	Dialogs  map[string]playermsg.DialogDoc `json:"dialogs"`
}

type nodeEvent struct {
	Type  string            `json:"type"`
	Data  heartbeatResponse `json:"data"`
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type profileSummary struct {
	ID           string `json:"id"`
	UUID         string `json:"uuid"`
	ProtocolName string `json:"protocol_name"`
	Primary      bool   `json:"primary"`
}

type profilePolicy struct {
	MaxProfiles    int  `json:"max_profiles"`
	CanCreate      bool `json:"can_create"`
	AutoJoinSingle bool `json:"auto_join_single_profile"`
}

type resolveResponse struct {
	Player *struct {
		UUID         string `json:"uuid"`
		Kind         string `json:"kind"`
		ProtocolName string `json:"protocol_name"`
	} `json:"player"`
	Passport struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Kind     string `json:"kind"`
		Locked   bool   `json:"locked"`
	} `json:"passport"`
	Profiles      []profileSummary `json:"profiles"`
	ProfilePolicy profilePolicy    `json:"profile_policy"`
	Auth          struct {
		Required          bool   `json:"required"`
		Kind              string `json:"kind"`
		Locked            bool   `json:"locked"`
		Username          string `json:"username"`
		Remembered        bool   `json:"remembered"`
		RememberExpiresAt string `json:"remember_expires_at"`
	} `json:"auth"`
}

type verifySessionResponse struct {
	Profile verifiedProfileData `json:"profile"`
}

type verifiedSessionResult struct {
	Profile             limbgo.VerifiedProfile
	PassportID          string
	PassportPreexisting bool
}

type verifiedProfileData struct {
	UUID                string                `json:"uuid"`
	Name                string                `json:"name"`
	Properties          []profilePropertyData `json:"properties"`
	Source              string                `json:"source"`
	Verified            bool                  `json:"verified"`
	PassportID          string                `json:"passport_id"`
	PassportPreexisting bool                  `json:"passport_preexisting"`
}

type profilePropertyData struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Signature string `json:"signature,omitempty"`
}

type targetResponse struct {
	Target         downstreamTarget      `json:"target"`
	LimboBlueprint *limboBlueprintData   `json:"limbo_blueprint"`
	PlayerMessages playerMessagesPayload `json:"player_messages"`
}

type loginPolicyResponse struct {
	LoginMode      string               `json:"login_mode"`
	Reason         string               `json:"reason"`
	PremiumProfile *verifiedProfileData `json:"premium_profile,omitempty"`
}

type limboBlueprintData struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	SHA256          string         `json:"sha256"`
	Missing         bool           `json:"missing"`
	Config          map[string]any `json:"config"`
	SchematicBase64 string         `json:"schematic_base64"`
}

type grantResponse struct {
	Token  string           `json:"token"`
	Target downstreamTarget `json:"target"`
}

type downstreamTarget struct {
	ServerID      string `json:"server_id"`
	DisplayName   string `json:"display_name"`
	TransferHost  string `json:"transfer_host"`
	TransferPort  int    `json:"transfer_port"`
	MOTD          string `json:"motd"`
	ServerIcon    string `json:"server_icon"`
	OnlinePlayers int    `json:"online_players"`
	MaxPlayers    int    `json:"max_players"`
}

func (c *coreClient) heartbeat(ctx context.Context, protocolPack protocolPackInfo) (heartbeatResponse, error) {
	return postJSON[heartbeatResponse](ctx, c, "/api/node/heartbeat", map[string]any{
		"kind":                 "limbo_portal",
		"name":                 c.cfg.NodeName,
		"instance_fingerprint": instanceFingerprint(c.cfg),
		"plugin_version":       version,
		"protocol_pack":        protocolPack,
		"network":              c.wan.Report(ctx),
	})
}

func (p *portal) protocolPackReport() protocolPackInfo {
	p.protocolMu.RLock()
	lastError := p.protocolError
	p.protocolMu.RUnlock()
	loaded, err := p.protocols.ProtocolPack()
	if err != nil {
		return protocolPackInfo{LastError: err.Error()}
	}
	metadata := portalProtocolMetadata(loaded)
	return protocolPackInfo{
		Name:              metadata.Name,
		Version:           metadata.Version,
		SHA256:            metadata.SHA256,
		Protocols:         metadata.Protocols,
		MinecraftVersions: metadata.MinecraftVersions,
		LastError:         lastError,
	}
}

func portalProtocolMetadata(loaded *protocolpack.Pack) protocolpack.Metadata {
	metadata := loaded.Metadata()
	metadata.Protocols = metadata.Protocols[:0]
	metadata.MinecraftVersions = metadata.MinecraftVersions[:0]
	for _, descriptor := range loaded.Manifest().Protocols {
		if !descriptor.Layout.PortalDialog {
			continue
		}
		metadata.Protocols = append(metadata.Protocols, descriptor.Protocol)
		metadata.MinecraftVersions = append(metadata.MinecraftVersions, descriptor.MinecraftVersions...)
	}
	return metadata
}

func (p *portal) syncProtocolPack(ctx context.Context, desired protocolPackSync) error {
	desiredSHA := strings.TrimSpace(desired.Configured.SHA256)
	if desiredSHA == "" {
		return nil
	}
	p.protocolSyncMu.Lock()
	defer p.protocolSyncMu.Unlock()
	current, err := p.protocols.ProtocolPack()
	if err == nil && current.Metadata().SHA256 == desiredSHA {
		p.setProtocolError("")
		return nil
	}
	if err == nil && keepNewerEmbeddedProtocolPack(current, desired) {
		p.setProtocolError("")
		p.logger.Debug("keeping newer embedded Authman protocol pack over Core builtin",
			"active_sha256", current.Metadata().SHA256,
			"active_protocols", portalProtocolMetadata(current).Protocols,
			"configured_sha256", desiredSHA,
			"configured_protocols", desired.Configured.Protocols,
		)
		return nil
	}
	downloadPath := strings.TrimSpace(desired.DownloadPath)
	if !strings.HasPrefix(downloadPath, "/api/node/limbo/") {
		downloadPath = "/api/node/limbo/protocol-pack"
	}
	raw, err := p.client.fetchProtocolPack(ctx, downloadPath)
	if err != nil {
		p.setProtocolError(err.Error())
		return err
	}
	loaded, err := protocolpack.LoadZip(raw)
	if err != nil {
		p.setProtocolError(err.Error())
		return fmt.Errorf("validate downloaded protocol pack: %w", err)
	}
	metadata := loaded.Metadata()
	if metadata.SHA256 != desiredSHA {
		err := fmt.Errorf("downloaded protocol pack sha256 %s does not match configured %s", metadata.SHA256, desiredSHA)
		p.setProtocolError(err.Error())
		return err
	}
	if _, err := p.protocols.Update(loaded); err != nil {
		p.setProtocolError(err.Error())
		return err
	}
	p.setProtocolError("")
	p.logger.Info("activated Authman protocol pack", "source", desired.Source, "name", metadata.Name, "version", metadata.Version, "sha256", metadata.SHA256, "minecraft_versions", portalProtocolMetadata(loaded).MinecraftVersions)
	return nil
}

func keepNewerEmbeddedProtocolPack(current *protocolpack.Pack, desired protocolPackSync) bool {
	if current == nil || !strings.EqualFold(strings.TrimSpace(desired.Source), "builtin") {
		return false
	}
	embedded, err := protocolpack.Default()
	if err != nil || current.Metadata().SHA256 != embedded.Metadata().SHA256 {
		return false
	}
	currentMax, currentOK := maxProtocol(portalProtocolMetadata(current).Protocols)
	desiredMax, desiredOK := maxProtocol(desired.Configured.Protocols)
	return currentOK && desiredOK && currentMax > desiredMax
}

func maxProtocol(protocols []int32) (int32, bool) {
	if len(protocols) == 0 {
		return 0, false
	}
	maximum := protocols[0]
	for _, protocol := range protocols[1:] {
		if protocol > maximum {
			maximum = protocol
		}
	}
	return maximum, true
}

func (p *portal) setProtocolError(value string) {
	p.protocolMu.Lock()
	p.protocolError = truncateProtocolError(value)
	p.protocolMu.Unlock()
}

func truncateProtocolError(value string) string {
	if len(value) <= 1000 {
		return value
	}
	return value[:1000]
}

func (c *coreClient) eventStream(ctx context.Context) (*websocket.Conn, error) {
	config, err := websocket.NewConfig(coreWebSocketURL(c.cfg.CoreURL, "/api/node/events"), strings.TrimRight(strings.TrimSpace(c.cfg.CoreURL), "/"))
	if err != nil {
		return nil, err
	}
	config.Header.Set("Authorization", "Bearer "+c.cfg.NodeToken)
	config.Header.Set("X-Authman-Instance", instanceFingerprint(c.cfg))
	return config.DialContext(ctx)
}

func (c *coreClient) verifySession(ctx context.Context, proof limbgo.SessionProof) (verifiedSessionResult, error) {
	res, err := postJSON[verifySessionResponse](ctx, c, "/api/node/limbo/sessions/verify", map[string]any{
		"username":         proof.Username,
		"server_id":        proof.ServerID,
		"remote_ip":        proof.RemoteIP,
		"protocol_version": proof.ProtocolVersion,
		"requested_host":   proof.RequestedHost,
	})
	if err != nil {
		return verifiedSessionResult{}, err
	}
	return verifiedSessionResult{
		Profile: limbgo.VerifiedProfile{
			UUID:       res.Profile.UUID,
			Name:       res.Profile.Name,
			Properties: limbgoProfileProperties(res.Profile.Properties),
			Source:     res.Profile.Source,
			Verified:   res.Profile.Verified,
		},
		PassportID:          res.Profile.PassportID,
		PassportPreexisting: res.Profile.PassportPreexisting,
	}, nil
}

func (c *coreClient) resolvePlayer(ctx context.Context, player limbgo.Player) (resolveResponse, error) {
	return postJSON[resolveResponse](ctx, c, "/api/node/players/resolve", map[string]any{
		"username":           player.Name,
		"login_mode":         string(player.LoginMode),
		"auth_source":        player.AuthSource,
		"verified":           player.Verified,
		"verified_uuid":      player.UUID,
		"remote_ip":          remoteIP(player.RemoteAddr),
		"profile_properties": coreProfileProperties(player.ProfileProperties),
	})
}

func (c *coreClient) resolveLoginPolicy(ctx context.Context, req limbgo.LoginRequest) (loginPolicyResponse, error) {
	return postJSON[loginPolicyResponse](ctx, c, "/api/node/limbo/login-policy", map[string]any{
		"username":         req.Username,
		"claimed_uuid":     req.ClaimedUUID,
		"remote_ip":        remoteIP(req.RemoteAddr),
		"protocol_version": req.ProtocolVersion,
		"requested_host":   req.RequestedHost,
	})
}

func (c *coreClient) authenticate(ctx context.Context, username, password string, remoteIP string) error {
	_, err := postJSON[map[string]any](ctx, c, "/api/node/players/authenticate", map[string]any{"username": username, "password": password, "remote_ip": remoteIP})
	return err
}

func (c *coreClient) rememberAuth(ctx context.Context, passportID string, remoteIP string, reason string) error {
	_, err := postJSON[map[string]any](ctx, c, "/api/node/players/remember-auth", map[string]any{
		"passport_id": passportID,
		"remote_ip":   remoteIP,
		"reason":      reason,
	})
	return err
}

func (c *coreClient) registerOffline(ctx context.Context, username string, password string, requestedHost string, remoteIP string) (resolveResponse, error) {
	return postJSON[resolveResponse](ctx, c, "/api/node/players/register-offline", map[string]any{
		"username":       username,
		"password":       password,
		"requested_host": requestedHost,
		"remote_ip":      remoteIP,
	})
}

func (c *coreClient) resolveTarget(ctx context.Context, requestedHost string, protocolVersion int, remoteIP string) (targetResponse, error) {
	res, err := postJSON[targetResponse](ctx, c, "/api/node/limbo/targets/resolve", map[string]any{
		"requested_host":   requestedHost,
		"remote_ip":        remoteIP,
		"protocol_version": protocolVersion,
	})
	return res, err
}

func (c *coreClient) fetchBlueprint(ctx context.Context, id string) (limboBlueprintData, error) {
	return getJSON[limboBlueprintData](ctx, c, "/api/node/limbo/blueprints/"+url.PathEscape(strings.TrimSpace(id)))
}

func (c *coreClient) fetchProtocolPack(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, coreURL(c.cfg.CoreURL, path), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.NodeToken)
	req.Header.Set("X-Authman-Instance", instanceFingerprint(c.cfg))
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Authman protocol pack download returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, protocolpack.MaxArchiveBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > protocolpack.MaxArchiveBytes {
		return nil, fmt.Errorf("Authman protocol pack download has invalid size %d", len(raw))
	}
	return raw, nil
}

func (c *coreClient) createGrant(ctx context.Context, passportID, playerID, username, serverID, requestedHost, source string, remoteIP string, protocolVersion int) (grantResponse, error) {
	return postJSON[grantResponse](ctx, c, "/api/node/limbo/transfer-grants", map[string]any{
		"passport_id":      passportID,
		"player_id":        playerID,
		"username":         username,
		"server_id":        serverID,
		"requested_host":   requestedHost,
		"source":           source,
		"remote_ip":        remoteIP,
		"protocol_version": protocolVersion,
	})
}

func (c *coreClient) createProfile(ctx context.Context, passportID, username, protocolName string, remoteIP string) (resolveResponse, error) {
	return postJSON[resolveResponse](ctx, c, "/api/node/profiles/create", map[string]any{
		"passport_id":   passportID,
		"username":      username,
		"protocol_name": protocolName,
		"remote_ip":     remoteIP,
	})
}

func remoteIP(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return strings.Trim(strings.TrimSpace(addr.String()), "[]")
	}
	return strings.Trim(strings.TrimSpace(host), "[]")
}

type coreAPIError struct {
	Status  int
	Code    string
	Message string
}

func (e coreAPIError) Error() string {
	if e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return fmt.Sprintf("Authman returned HTTP %d", e.Status)
}

func postJSON[T any](ctx context.Context, c *coreClient, path string, body map[string]any) (T, error) {
	var out T
	payload, err := json.Marshal(body)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, coreURL(c.cfg.CoreURL, path), bytes.NewReader(payload))
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.NodeToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Authman-Instance", instanceFingerprint(c.cfg))
	resp, err := c.client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	var envelope struct {
		Data  T `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return out, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if envelope.Error != nil {
			return out, coreAPIError{Status: resp.StatusCode, Code: envelope.Error.Code, Message: envelope.Error.Message}
		}
		return out, coreAPIError{Status: resp.StatusCode}
	}
	return envelope.Data, nil
}

func getJSON[T any](ctx context.Context, c *coreClient, path string) (T, error) {
	var out T
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, coreURL(c.cfg.CoreURL, path), nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.NodeToken)
	req.Header.Set("X-Authman-Instance", instanceFingerprint(c.cfg))
	resp, err := c.client.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	var envelope struct {
		Data  T `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return out, err
	}
	if resp.StatusCode >= 400 || envelope.Error != nil {
		if envelope.Error != nil {
			return out, coreAPIError{Status: resp.StatusCode, Code: envelope.Error.Code, Message: envelope.Error.Message}
		}
		return out, coreAPIError{Status: resp.StatusCode}
	}
	return envelope.Data, nil
}

func coreURL(base string, path string) string {
	return strings.TrimRight(strings.TrimSpace(base), "/") + "/" + strings.TrimLeft(path, "/")
}

func coreWebSocketURL(base string, path string) string {
	raw := coreURL(base, path)
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	switch parsed.Scheme {
	case "https":
		parsed.Scheme = "wss"
	case "http", "":
		parsed.Scheme = "ws"
	}
	return parsed.String()
}

func instanceFingerprint(cfg config) string {
	seed := cfg.NodeName + "|" + cfg.Listen + "|" + cfg.CoreURL
	return "limbo-" + strconv.FormatUint(fnv64(seed), 16)
}

func sleepContext(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		delay = time.Second
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func intFromMap(values map[string]any, key string) int {
	if values == nil {
		return 0
	}
	switch value := values[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		n, _ := value.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(value))
		return n
	default:
		return 0
	}
}

func boolFromMap(values map[string]any, key string, fallback bool) bool {
	if values == nil {
		return fallback
	}
	switch value := values[key].(type) {
	case bool:
		return value
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		if err == nil {
			return parsed
		}
		return fallback
	default:
		return fallback
	}
}

func clampInt(value, min, max int) int {
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

func fnv64(text string) uint64 {
	var h uint64 = 1469598103934665603
	for _, b := range []byte(text) {
		h ^= uint64(b)
		h *= 1099511628211
	}
	return h
}

func coreProfileProperties(properties []limbgo.ProfileProperty) []profilePropertyData {
	out := make([]profilePropertyData, 0, len(properties))
	for _, property := range properties {
		name := strings.TrimSpace(property.Name)
		if name == "" {
			continue
		}
		out = append(out, profilePropertyData{
			Name:      name,
			Value:     property.Value,
			Signature: property.Signature,
		})
	}
	return out
}

func limbgoProfileProperties(properties []profilePropertyData) []limbgo.ProfileProperty {
	out := make([]limbgo.ProfileProperty, 0, len(properties))
	for _, property := range properties {
		name := strings.TrimSpace(property.Name)
		if name == "" {
			continue
		}
		out = append(out, limbgo.ProfileProperty{
			Name:      name,
			Value:     property.Value,
			Signature: property.Signature,
		})
	}
	return out
}
