package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/RoselleMC/authman/core/internal/audit"
	"github.com/RoselleMC/authman/core/internal/auth"
	"github.com/RoselleMC/authman/core/internal/extensions"
	"github.com/RoselleMC/authman/core/internal/identity"
	"github.com/RoselleMC/authman/core/internal/mojang"
	"github.com/RoselleMC/authman/core/internal/node"
	"github.com/RoselleMC/authman/core/internal/rbac"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Postgres struct {
	pool *pgxpool.Pool
}

const passportSelectColumns = "uuid, kind, uuid, username, username_normalized, raw_offline_name, status, skin_source, registration_server_id, last_seen_server_id, last_seen_at, last_seen_ip, last_seen_geo, attributes, created_at, updated_at"
const profileSelectColumns = "uuid, uuid, protocol_name, normalized_name, display_name, status, skin_source, profile_properties, created_from_passport_id, last_seen_server_id, last_seen_at, last_seen_ip, last_seen_geo, attributes, created_at, updated_at"
const nodeSelectColumns = "id, server_id, mode, name, token_hash, token_fingerprint, instance_fingerprint, plugin_version, velocity_version, disabled, runtime_config, created_at, last_heartbeat_at"
const limboBlueprintSelectColumns = "id, name, description, filename, content_type, size_bytes, sha256, schematic, preview, config, created_at, updated_at"
const limboProtocolBundleSelectColumns = "node_id, name, version, filename, content_type, size_bytes, sha256, protocols, minecraft_versions, archive, created_at, updated_at"
const limboProtocolStatusSelectColumns = "node_id, name, version, sha256, protocols, minecraft_versions, last_error, reported_at, updated_at"
const velocityRuntimeReleaseSelectColumns = "id, version, api_version, entrypoint, filename, content_type, size_bytes, sha256, artifact, created_at, updated_at"
const velocityRuntimeStatusSelectColumns = "node_id, state, api_version, version, sha256, target_version, target_sha256, last_error, reported_at, updated_at"
const profileSkinSelectColumns = "profile_id, model, skin_png, skin_content_type, skin_sha256, COALESCE(cape_png, ''::bytea), COALESCE(cape_content_type, ''), COALESCE(cape_sha256, ''), COALESCE(elytra_png, ''::bytea), COALESCE(elytra_content_type, ''), COALESCE(elytra_sha256, ''), created_at, updated_at"
const passportSkinSelectColumns = "passport_id, model, skin_png, skin_content_type, skin_sha256, COALESCE(cape_png, ''::bytea), COALESCE(cape_content_type, ''), COALESCE(cape_sha256, ''), COALESCE(elytra_png, ''::bytea), COALESCE(elytra_content_type, ''), COALESCE(elytra_sha256, ''), created_at, updated_at"
const externalAPITokenSelectColumns = "id, name, token_hash, token_fingerprint, status, created_by, call_count, last_used_at, last_used_ip, last_used_path, created_at, updated_at"
const portalLinkSelectColumns = "id, kind, player_id, suggested_profile_id, server_id, issued_by_node_id, token_hash, status, created_at, expires_at, used_at, revoked_at"
const ipGeoSourceSelectColumns = "id, catalog_id, name, source_type, format, data_family, source_url, github_repository, asset_pattern, homepage, license, enabled, weight, auto_update, update_interval_hours, storage_filename, original_filename, content_type, sha256, size_bytes, version, etag, last_modified, status, last_error, fields, supports_ipv4, supports_ipv6, last_checked_at, last_updated_at, next_check_at, created_at, updated_at"
const cdnAssetSelectColumns = "id, name, filename, content_type, storage_filename, size_bytes, sha1, sha256, created_at, updated_at"
const cdnNodeStatusSelectColumns = "node_id, observed_ip, geo, manifest_revision, cached_assets, cached_asset_ids, cached_bytes, active_transfers, active_delivery_ids, egress_bytes_per_second, completed_transfers, failed_transfers, last_sync_at, last_sync_error, reachable, probe_latency_millis, probe_error, last_probe_at, reported_at, updated_at"
const cdnDeliverySelectColumns = "id, asset_id, node_id, passport_id, profile_id, server_id, player_ip, player_geo, status, client_status, bytes_delivered, last_error, created_at, expires_at, started_at, completed_at, updated_at"

func OpenPostgres(ctx context.Context, databaseURL string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	return &Postgres{pool: pool}, nil
}

func (p *Postgres) Close() {
	p.pool.Close()
}

func (p *Postgres) Migrate(ctx context.Context) error {
	_, err := p.pool.Exec(ctx, postgresSchema)
	return err
}

func (p *Postgres) CreateOfflinePassportProfile(ctx context.Context, rawName string, protocolName string, passwordHash string, encryptedPassword string, keyFingerprint string) (identity.PassportProfile, error) {
	if strings.TrimSpace(protocolName) == "" {
		protocolName = rawName
	}
	passport, err := identity.NewOfflinePassport("", rawName)
	if err != nil {
		return identity.PassportProfile{}, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.PassportProfile{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO passports (uuid, kind, username, username_normalized, raw_offline_name, status, skin_source, created_at, updated_at)
		VALUES ($1, 'offline', $2, $3, $4, $5, $6, $7, $8)
	`, passport.UUID.String(), passport.Username, passport.UsernameNormalized, passport.RawOfflineName, passport.Status, NormalizePassportSkinSource(passport.Kind, passport.SkinSource), passport.CreatedAt, passport.UpdatedAt); err != nil {
		return identity.PassportProfile{}, err
	}
	normalizedProfileName, err := identity.NormalizeProtocolName(protocolName)
	if err != nil {
		return identity.PassportProfile{}, err
	}
	profile, err := identity.NewOfflineProfile("", normalizedProfileName.Protocol, passport.ID)
	if err != nil {
		return identity.PassportProfile{}, err
	}
	propsJSON, err := json.Marshal(profile.ProfileProperties)
	if err != nil {
		return identity.PassportProfile{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO profiles (uuid, protocol_name, normalized_name, display_name, status, skin_source, profile_properties, created_from_passport_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10)
	`, profile.UUID.String(), profile.ProtocolName, profile.NormalizedName, profile.DisplayName, profile.Status, profile.SkinSource, string(propsJSON), passport.ID, profile.CreatedAt, profile.UpdatedAt); err != nil {
		return identity.PassportProfile{}, err
	}
	link := identity.ProfilePassportLink{ProfileID: profile.ID, PassportID: passport.ID, IsPrimary: true}
	if _, err := tx.Exec(ctx, `
		INSERT INTO profile_passport_links (profile_id, passport_id, is_primary, linked_at)
		VALUES ($1, $2, true, $3)
	`, link.ProfileID, link.PassportID, link.LinkedAt); err != nil {
		return identity.PassportProfile{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO offline_passport_credentials (passport_id, password_hash, encrypted_password, password_key_fingerprint)
		VALUES ($1, $2, $3, $4)
	`, passport.ID, passwordHash, encryptedPassword, keyFingerprint); err != nil {
		return identity.PassportProfile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.PassportProfile{}, err
	}
	return identity.PassportProfile{Passport: passport, Profile: profile, Link: link}, nil
}

func (p *Postgres) UpsertPremiumPassportProfile(ctx context.Context, name string, uuid identity.UUID, properties []identity.ProfileProperty) (identity.PassportProfile, error) {
	protocolName := strings.TrimSpace(name)
	if protocolName == "" {
		return identity.PassportProfile{}, fmt.Errorf("premium name is required")
	}
	propsJSON, err := json.Marshal(properties)
	if err != nil {
		return identity.PassportProfile{}, err
	}
	passport := identity.NewPremiumPassport("", protocolName, uuid)
	var profile identity.Profile
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.PassportProfile{}, err
	}
	defer tx.Rollback(ctx)
	passport, err = scanPassportRow(tx.QueryRow(ctx, `
		INSERT INTO passports (uuid, kind, username, username_normalized, status, skin_source, created_at, updated_at)
		VALUES ($1, 'premium', $2, $3, 'active', $4, $5, $6)
		ON CONFLICT (uuid) DO UPDATE
		SET username = EXCLUDED.username,
			username_normalized = EXCLUDED.username_normalized,
			updated_at = now()
		RETURNING `+passportSelectColumns+`
	`, passport.UUID.String(), passport.Username, strings.ToLower(passport.Username), NormalizePassportSkinSource(passport.Kind, passport.SkinSource), passport.CreatedAt, passport.UpdatedAt))
	if err != nil {
		return identity.PassportProfile{}, err
	}
	existingProfile, profileErr := scanProfileRow(tx.QueryRow(ctx, `
		SELECT `+profileSelectColumns+`
		FROM profiles p
		JOIN profile_passport_links l ON l.profile_id = p.uuid
		WHERE l.passport_id = $1 AND l.is_primary = true
		LIMIT 1
	`, passport.ID))
	if profileErr == nil {
		profile = existingProfile
		profile, err = scanProfileRow(tx.QueryRow(ctx, `
			UPDATE profiles
			SET profile_properties = $2::jsonb,
				updated_at = now()
			WHERE uuid = $1
			RETURNING `+profileSelectColumns+`
		`, profile.ID, string(propsJSON)))
		if err != nil {
			return identity.PassportProfile{}, err
		}
	} else {
		normalizedProfileName, err := identity.NormalizeProtocolName(protocolName)
		if err != nil {
			return identity.PassportProfile{}, err
		}
		profile, err = identity.NewPremiumProfile("", normalizedProfileName.Protocol, uuid, properties, passport.ID)
		if err != nil {
			return identity.PassportProfile{}, err
		}
		profile, err = scanProfileRow(tx.QueryRow(ctx, `
			INSERT INTO profiles (uuid, protocol_name, normalized_name, display_name, status, skin_source, profile_properties, created_from_passport_id)
			VALUES ($1, $2, $3, $4, 'active', 'passport', $5::jsonb, $6)
			RETURNING `+profileSelectColumns+`
		`, profile.UUID.String(), profile.ProtocolName, profile.NormalizedName, profile.DisplayName, string(propsJSON), passport.ID))
		if err != nil {
			return identity.PassportProfile{}, err
		}
	}
	link := identity.ProfilePassportLink{ProfileID: profile.ID, PassportID: passport.ID, IsPrimary: true, LinkedAt: time.Now().UTC()}
	if _, err := tx.Exec(ctx, `
		UPDATE profile_passport_links SET is_primary = false WHERE passport_id = $1
	`, passport.ID); err != nil {
		return identity.PassportProfile{}, err
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO profile_passport_links (profile_id, passport_id, is_primary, linked_at)
		VALUES ($1, $2, true, now())
		ON CONFLICT (profile_id, passport_id) DO UPDATE
		SET is_primary = true
		RETURNING linked_at
	`, link.ProfileID, link.PassportID).Scan(&link.LinkedAt); err != nil {
		return identity.PassportProfile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.PassportProfile{}, err
	}
	return identity.PassportProfile{Passport: passport, Profile: profile, Link: link}, nil
}

func (p *Postgres) CreateOfflinePlayer(ctx context.Context, rawName string, passwordHash string) (identity.Player, error) {
	pp, err := p.CreateOfflinePassportProfile(ctx, rawName, rawName, passwordHash, "", "")
	if err == nil {
		return identity.PlayerFromPassportProfileLink(pp), nil
	}
	return identity.Player{}, err
}

func (p *Postgres) UpsertPremiumPlayer(ctx context.Context, name string, uuid identity.UUID, properties []identity.ProfileProperty) (identity.Player, error) {
	pp, err := p.UpsertPremiumPassportProfile(ctx, name, uuid, properties)
	if err == nil {
		return identity.PlayerFromPassportProfileLink(pp), nil
	}
	return identity.Player{}, err
}

func (p *Postgres) GetPassportByID(ctx context.Context, id string) (identity.Passport, error) {
	passport, err := scanPassportRow(p.pool.QueryRow(ctx, `
		SELECT `+passportSelectColumns+`
		FROM passports
		WHERE uuid = $1
	`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Passport{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	return passport, err
}

func (p *Postgres) GetPassportByUsername(ctx context.Context, username string) (identity.Passport, error) {
	name, err := identity.NormalizeOfflineName(username)
	if err != nil {
		return identity.Passport{}, err
	}
	passport, err := scanPassportRow(p.pool.QueryRow(ctx, `
		SELECT `+passportSelectColumns+`
		FROM passports
		WHERE kind = 'offline' AND username_normalized = $1
	`, name.Normalized))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Passport{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	return passport, err
}

func (p *Postgres) GetProfileByID(ctx context.Context, id string) (identity.Profile, error) {
	profile, err := scanProfileRow(p.pool.QueryRow(ctx, `
		SELECT `+profileSelectColumns+`
		FROM profiles
		WHERE uuid = $1
	`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	}
	return profile, err
}

func (p *Postgres) GetProfileByProtocolName(ctx context.Context, protocolName string) (identity.Profile, error) {
	name := strings.ToLower(strings.TrimSpace(protocolName))
	if name == "" {
		return identity.Profile{}, fmt.Errorf("protocol name is required")
	}
	rows, err := p.pool.Query(ctx, `
		SELECT `+profileSelectColumns+`
		FROM profiles
		WHERE lower(protocol_name) = $1
		LIMIT 2
	`, name)
	if err != nil {
		return identity.Profile{}, err
	}
	defer rows.Close()
	var matches []identity.Profile
	for rows.Next() {
		profile, err := scanProfileRow(rows)
		if err != nil {
			return identity.Profile{}, err
		}
		matches = append(matches, profile)
	}
	if err := rows.Err(); err != nil {
		return identity.Profile{}, err
	}
	switch len(matches) {
	case 0:
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	case 1:
		return matches[0], nil
	default:
		return identity.Profile{}, fmt.Errorf("profile protocol name is ambiguous: %w", ErrNotFound)
	}
}

func (p *Postgres) GetPassportForProfile(ctx context.Context, profileID string) (identity.Passport, error) {
	passport, err := scanPassportRow(p.pool.QueryRow(ctx, `
		SELECT `+passportSelectColumns+`
		FROM passports p
		JOIN profile_passport_links l ON l.passport_id = p.uuid
		JOIN profiles profile ON profile.uuid = l.profile_id
		WHERE l.profile_id = $1
		ORDER BY (p.uuid = profile.created_from_passport_id) DESC, l.linked_at, p.uuid
		LIMIT 1
	`, profileID))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Passport{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	return passport, err
}

func (p *Postgres) GetProfilePassportBinding(ctx context.Context, profileID string, passportID string) (ProfilePassportBinding, error) {
	var link identity.ProfilePassportLink
	err := p.pool.QueryRow(ctx, `
		SELECT profile_id, passport_id, is_primary, linked_at
		FROM profile_passport_links
		WHERE profile_id = $1 AND passport_id = $2
	`, strings.TrimSpace(profileID), strings.TrimSpace(passportID)).Scan(&link.ProfileID, &link.PassportID, &link.IsPrimary, &link.LinkedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProfilePassportBinding{}, fmt.Errorf("profile link not found: %w", ErrNotFound)
	}
	if err != nil {
		return ProfilePassportBinding{}, err
	}
	passport, err := p.GetPassportByID(ctx, link.PassportID)
	if err != nil {
		return ProfilePassportBinding{}, err
	}
	return ProfilePassportBinding{Passport: passport, Link: link}, nil
}

func (p *Postgres) ListPassportsForProfile(ctx context.Context, profileID string) []ProfilePassportBinding {
	rows, err := p.pool.Query(ctx, `
		SELECT profile_id, passport_id, is_primary, linked_at
		FROM profile_passport_links
		WHERE profile_id = $1
		ORDER BY linked_at, passport_id
	`, strings.TrimSpace(profileID))
	if err != nil {
		return nil
	}
	defer rows.Close()
	links := make([]identity.ProfilePassportLink, 0)
	for rows.Next() {
		var link identity.ProfilePassportLink
		if err := rows.Scan(&link.ProfileID, &link.PassportID, &link.IsPrimary, &link.LinkedAt); err == nil {
			links = append(links, link)
		}
	}
	out := make([]ProfilePassportBinding, 0, len(links))
	for _, link := range links {
		if passport, err := p.GetPassportByID(ctx, link.PassportID); err == nil {
			out = append(out, ProfilePassportBinding{Passport: passport, Link: link})
		}
	}
	return out
}

func (p *Postgres) GetPrimaryProfileForPassport(ctx context.Context, passportID string) (identity.Profile, error) {
	profile, err := scanProfileRow(p.pool.QueryRow(ctx, `
		SELECT `+profileSelectColumns+`
		FROM profiles p
		JOIN profile_passport_links l ON l.profile_id = p.uuid
		WHERE l.passport_id = $1
		ORDER BY l.is_primary DESC, l.linked_at ASC
		LIMIT 1
	`, passportID))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	}
	return profile, err
}

func (p *Postgres) GetProfileSkin(ctx context.Context, profileID string) (ProfileSkin, error) {
	skin, err := scanProfileSkinRow(p.pool.QueryRow(ctx, `
		SELECT `+profileSkinSelectColumns+`
		FROM profile_skins
		WHERE profile_id = $1
	`, strings.TrimSpace(profileID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return ProfileSkin{}, fmt.Errorf("profile skin not found: %w", ErrNotFound)
	}
	return skin, err
}

func (p *Postgres) SetProfileSkin(ctx context.Context, profileID string, skin ProfileSkin, properties []identity.ProfileProperty) (identity.Profile, error) {
	profileID = strings.TrimSpace(profileID)
	if profileID == "" {
		return identity.Profile{}, fmt.Errorf("profile id is required")
	}
	propsJSON, err := json.Marshal(properties)
	if err != nil {
		return identity.Profile{}, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.Profile{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO profile_skins (
			profile_id, model, skin_png, skin_content_type, skin_sha256,
			cape_png, cape_content_type, cape_sha256,
			elytra_png, elytra_content_type, elytra_sha256
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (profile_id) DO UPDATE
		SET model = EXCLUDED.model,
			skin_png = EXCLUDED.skin_png,
			skin_content_type = EXCLUDED.skin_content_type,
			skin_sha256 = EXCLUDED.skin_sha256,
			cape_png = EXCLUDED.cape_png,
			cape_content_type = EXCLUDED.cape_content_type,
			cape_sha256 = EXCLUDED.cape_sha256,
			elytra_png = EXCLUDED.elytra_png,
			elytra_content_type = EXCLUDED.elytra_content_type,
			elytra_sha256 = EXCLUDED.elytra_sha256,
			updated_at = now()
	`, profileID, normalizeSkinModel(skin.Model), skin.SkinPNG, defaultContentType(skin.SkinContentType), skin.SkinSHA256, nullableBytes(skin.CapePNG), nullString(skin.CapeContentType), nullString(skin.CapeSHA256), nullableBytes(skin.ElytraPNG), nullString(skin.ElytraContentType), nullString(skin.ElytraSHA256)); err != nil {
		return identity.Profile{}, err
	}
	profile, err := scanProfileRow(tx.QueryRow(ctx, `
		UPDATE profiles
		SET skin_source = 'custom',
			profile_properties = $2::jsonb,
			updated_at = now()
		WHERE uuid = $1
		RETURNING `+profileSelectColumns+`
	`, profileID, string(propsJSON)))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	}
	if err != nil {
		return identity.Profile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.Profile{}, err
	}
	return profile, nil
}

func (p *Postgres) DeleteProfileSkin(ctx context.Context, profileID string, properties []identity.ProfileProperty, skinSource string) (identity.Profile, error) {
	profileID = strings.TrimSpace(profileID)
	propsJSON, err := json.Marshal(properties)
	if err != nil {
		return identity.Profile{}, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.Profile{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM profile_skins WHERE profile_id = $1`, profileID); err != nil {
		return identity.Profile{}, err
	}
	profile, err := scanProfileRow(tx.QueryRow(ctx, `
		UPDATE profiles
		SET skin_source = $2,
			profile_properties = $3::jsonb,
			updated_at = now()
		WHERE uuid = $1
		RETURNING `+profileSelectColumns+`
	`, profileID, normalizeSkinSource(skinSource), string(propsJSON)))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	}
	if err != nil {
		return identity.Profile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.Profile{}, err
	}
	return profile, nil
}

func (p *Postgres) SetProfileSkinSource(ctx context.Context, profileID string, skinSource string, properties []identity.ProfileProperty) (identity.Profile, error) {
	profileID = strings.TrimSpace(profileID)
	propsJSON, err := json.Marshal(properties)
	if err != nil {
		return identity.Profile{}, err
	}
	profile, err := scanProfileRow(p.pool.QueryRow(ctx, `
		UPDATE profiles
		SET skin_source = $2,
			profile_properties = $3::jsonb,
			updated_at = now()
		WHERE uuid = $1
		RETURNING `+profileSelectColumns+`
	`, profileID, normalizeSkinSource(skinSource), string(propsJSON)))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	}
	return profile, err
}

func (p *Postgres) GetPassportSkin(ctx context.Context, passportID string) (PassportSkin, error) {
	skin, err := scanPassportSkinRow(p.pool.QueryRow(ctx, `
		SELECT `+passportSkinSelectColumns+`
		FROM passport_skins
		WHERE passport_id = $1
	`, strings.TrimSpace(passportID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return PassportSkin{}, fmt.Errorf("passport skin not found: %w", ErrNotFound)
	}
	return skin, err
}

func (p *Postgres) SetPassportSkin(ctx context.Context, passportID string, skin PassportSkin) (identity.Passport, error) {
	passportID = strings.TrimSpace(passportID)
	if passportID == "" {
		return identity.Passport{}, fmt.Errorf("passport id is required")
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.Passport{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO passport_skins (
			passport_id, model, skin_png, skin_content_type, skin_sha256,
			cape_png, cape_content_type, cape_sha256,
			elytra_png, elytra_content_type, elytra_sha256
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (passport_id) DO UPDATE
		SET model = EXCLUDED.model,
			skin_png = EXCLUDED.skin_png,
			skin_content_type = EXCLUDED.skin_content_type,
			skin_sha256 = EXCLUDED.skin_sha256,
			cape_png = EXCLUDED.cape_png,
			cape_content_type = EXCLUDED.cape_content_type,
			cape_sha256 = EXCLUDED.cape_sha256,
			elytra_png = EXCLUDED.elytra_png,
			elytra_content_type = EXCLUDED.elytra_content_type,
			elytra_sha256 = EXCLUDED.elytra_sha256,
			updated_at = now()
	`, passportID, normalizeSkinModel(skin.Model), skin.SkinPNG, defaultContentType(skin.SkinContentType), skin.SkinSHA256, nullableBytes(skin.CapePNG), nullString(skin.CapeContentType), nullString(skin.CapeSHA256), nullableBytes(skin.ElytraPNG), nullString(skin.ElytraContentType), nullString(skin.ElytraSHA256)); err != nil {
		return identity.Passport{}, err
	}
	passport, err := scanPassportRow(tx.QueryRow(ctx, `
		UPDATE passports
		SET skin_source = 'custom',
			updated_at = now()
		WHERE uuid = $1
		RETURNING `+passportSelectColumns+`
	`, passportID))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Passport{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	if err != nil {
		return identity.Passport{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.Passport{}, err
	}
	return passport, nil
}

func (p *Postgres) SetPassportSkinSource(ctx context.Context, passportID string, skinSource string) (identity.Passport, error) {
	passportID = strings.TrimSpace(passportID)
	if passportID == "" {
		return identity.Passport{}, fmt.Errorf("passport id is required")
	}
	passport, err := p.GetPassportByID(ctx, passportID)
	if err != nil {
		return identity.Passport{}, err
	}
	source := NormalizePassportSkinSource(passport.Kind, skinSource)
	passport, err = scanPassportRow(p.pool.QueryRow(ctx, `
		UPDATE passports
		SET skin_source = $2,
			updated_at = now()
		WHERE uuid = $1
		RETURNING `+passportSelectColumns+`
	`, passportID, source))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Passport{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	return passport, err
}

func (p *Postgres) DeletePassportSkin(ctx context.Context, passportID string) (identity.Passport, error) {
	passportID = strings.TrimSpace(passportID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.Passport{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM passport_skins WHERE passport_id = $1`, passportID); err != nil {
		return identity.Passport{}, err
	}
	passport, err := scanPassportRow(tx.QueryRow(ctx, `
		UPDATE passports
		SET skin_source = 'upstream',
			updated_at = now()
		WHERE uuid = $1
		RETURNING `+passportSelectColumns+`
	`, passportID))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Passport{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	if err != nil {
		return identity.Passport{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.Passport{}, err
	}
	return passport, nil
}

func (p *Postgres) ListProfilesForPassport(ctx context.Context, passportID string) []identity.Profile {
	rows, err := p.pool.Query(ctx, `
		SELECT `+profileSelectColumns+`
		FROM profiles p
		JOIN profile_passport_links l ON l.profile_id = p.uuid
		WHERE l.passport_id = $1
		ORDER BY l.is_primary DESC, p.protocol_name ASC
	`, passportID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []identity.Profile{}
	for rows.Next() {
		if profile, err := scanProfileRow(rows); err == nil {
			out = append(out, profile)
		}
	}
	return out
}

func (p *Postgres) ListPassports(ctx context.Context) []identity.Passport {
	rows, err := p.pool.Query(ctx, `
		SELECT `+passportSelectColumns+`
		FROM passports
		ORDER BY created_at DESC
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []identity.Passport{}
	for rows.Next() {
		if passport, err := scanPassportRow(rows); err == nil {
			out = append(out, passport)
		}
	}
	return out
}

func (p *Postgres) ListPassportsPage(ctx context.Context, query IdentityListQuery) ([]identity.Passport, int, error) {
	query = normalizeIdentityListQuery(query)
	where, args := identityPassportWhere(query)
	var total int
	if err := p.pool.QueryRow(ctx, "SELECT count(*) FROM passports"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, query.PageSize, (query.Page-1)*query.PageSize)
	rows, err := p.pool.Query(ctx, `
		SELECT `+passportSelectColumns+`
		FROM passports`+where+`
		ORDER BY `+passportOrderBy(query.Sort, query.Dir)+`
		LIMIT $`+strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []identity.Passport{}
	for rows.Next() {
		if passport, err := scanPassportRow(rows); err == nil {
			out = append(out, passport)
		} else {
			return nil, 0, err
		}
	}
	return out, total, rows.Err()
}

func (p *Postgres) ListProfiles(ctx context.Context) []identity.Profile {
	rows, err := p.pool.Query(ctx, `
		SELECT `+profileSelectColumns+`
		FROM profiles
		ORDER BY protocol_name ASC
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []identity.Profile{}
	for rows.Next() {
		if profile, err := scanProfileRow(rows); err == nil {
			out = append(out, profile)
		}
	}
	return out
}

func (p *Postgres) ListProfilesPage(ctx context.Context, query IdentityListQuery) ([]identity.Profile, int, error) {
	query = normalizeIdentityListQuery(query)
	where, args := identityProfileWhere(query)
	var total int
	if err := p.pool.QueryRow(ctx, "SELECT count(*) FROM profiles"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, query.PageSize, (query.Page-1)*query.PageSize)
	rows, err := p.pool.Query(ctx, `
		SELECT `+profileSelectColumns+`
		FROM profiles`+where+`
		ORDER BY `+profileOrderBy(query.Sort, query.Dir)+`
		LIMIT $`+strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []identity.Profile{}
	for rows.Next() {
		if profile, err := scanProfileRow(rows); err == nil {
			out = append(out, profile)
		} else {
			return nil, 0, err
		}
	}
	return out, total, rows.Err()
}

func normalizeIdentityListQuery(query IdentityListQuery) IdentityListQuery {
	if query.Page <= 0 {
		query.Page = 1
	}
	if query.PageSize <= 0 {
		query.PageSize = 25
	} else if query.PageSize > 100 {
		query.PageSize = 100
	}
	query.Search = strings.TrimSpace(query.Search)
	query.Kind = strings.TrimSpace(query.Kind)
	query.Status = strings.TrimSpace(query.Status)
	query.Binding = strings.TrimSpace(query.Binding)
	query.Sort = strings.TrimSpace(query.Sort)
	query.Dir = strings.TrimSpace(query.Dir)
	if query.Dir != "desc" {
		query.Dir = "asc"
	}
	return query
}

func identityPassportWhere(query IdentityListQuery) (string, []any) {
	where := []string{}
	args := []any{}
	next := func(value any) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args))
	}
	if query.Kind != "" {
		where = append(where, "kind = "+next(query.Kind))
	}
	if query.Status != "" {
		where = append(where, "status = "+next(query.Status))
	}
	if query.Search != "" {
		needle := "%" + query.Search + "%"
		where = append(where, "(uuid ILIKE "+next(needle)+" OR replace(uuid, '-', '') ILIKE "+next(needle)+" OR username ILIKE "+next(needle)+" OR username_normalized ILIKE "+next(needle)+" OR coalesce(raw_offline_name, '') ILIKE "+next(needle)+")")
	}
	if len(where) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(where, " AND "), args
}

func identityProfileWhere(query IdentityListQuery) (string, []any) {
	where := []string{}
	args := []any{}
	next := func(value any) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args))
	}
	if query.Status != "" {
		where = append(where, "status = "+next(query.Status))
	}
	if query.Binding == "bound" {
		where = append(where, "EXISTS (SELECT 1 FROM profile_passport_links l WHERE l.profile_id = profiles.uuid)")
	} else if query.Binding == "unbound" {
		where = append(where, "NOT EXISTS (SELECT 1 FROM profile_passport_links l WHERE l.profile_id = profiles.uuid)")
	}
	if query.Search != "" {
		needle := "%" + query.Search + "%"
		where = append(where, "(uuid ILIKE "+next(needle)+" OR replace(uuid, '-', '') ILIKE "+next(needle)+" OR protocol_name ILIKE "+next(needle)+" OR normalized_name ILIKE "+next(needle)+" OR display_name ILIKE "+next(needle)+" OR EXISTS (SELECT 1 FROM profile_passport_links l JOIN passports p ON p.uuid = l.passport_id WHERE l.profile_id = profiles.uuid AND p.username ILIKE "+next(needle)+"))")
	}
	if len(where) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(where, " AND "), args
}

func passportOrderBy(sortKey string, dir string) string {
	direction := "ASC"
	if dir == "desc" {
		direction = "DESC"
	}
	expr := "created_at"
	switch sortKey {
	case "username":
		expr = "lower(username)"
	case "profiles":
		expr = "(SELECT count(*) FROM profile_passport_links l WHERE l.passport_id = passports.uuid)"
	case "kind":
		expr = "kind"
	case "status":
		expr = "status"
	case "online":
		expr = "EXISTS (SELECT 1 FROM player_presences pp WHERE pp.passport_id = passports.uuid AND pp.ended_at IS NULL)"
	case "ban":
		expr = "EXISTS (SELECT 1 FROM player_bans b WHERE b.scope = 'passport' AND b.target_id = passports.uuid AND b.revoked_at IS NULL AND (b.expires_at IS NULL OR b.expires_at > now()))"
	case "uuid":
		expr = "uuid"
	case "lastSeen":
		expr = "last_seen_at"
	}
	return expr + " " + direction + " NULLS LAST, uuid ASC"
}

func downstreamPrivilegeOrderBy(sortKey string, dir string) string {
	direction := "ASC"
	if dir == "desc" {
		direction = "DESC"
	}
	expr := "lower(p.username)"
	switch sortKey {
	case "username":
		expr = "lower(p.username)"
	case "kind":
		expr = "p.kind"
	case "status":
		expr = "p.status"
	case "uuid":
		expr = "p.uuid"
	case "created":
		expr = "a.created_at"
	}
	return expr + " " + direction + " NULLS LAST, p.uuid ASC"
}

func profileOrderBy(sortKey string, dir string) string {
	direction := "ASC"
	if dir == "desc" {
		direction = "DESC"
	}
	expr := "lower(protocol_name)"
	switch sortKey {
	case "protocol":
		expr = "lower(protocol_name)"
	case "uuid":
		expr = "uuid"
	case "passport":
		expr = "(SELECT min(lower(p.username)) FROM profile_passport_links l JOIN passports p ON p.uuid = l.passport_id WHERE l.profile_id = profiles.uuid)"
	case "status":
		expr = "status"
	case "online":
		expr = "EXISTS (SELECT 1 FROM player_presences pp WHERE pp.profile_id = profiles.uuid AND pp.ended_at IS NULL)"
	case "ban":
		expr = "EXISTS (SELECT 1 FROM player_bans b WHERE b.scope = 'profile' AND b.target_id = profiles.uuid AND b.revoked_at IS NULL AND (b.expires_at IS NULL OR b.expires_at > now()))"
	case "lastSeen":
		expr = "last_seen_at"
	}
	return expr + " " + direction + " NULLS LAST, uuid ASC"
}

func (p *Postgres) CreateProfile(ctx context.Context, profile identity.Profile) (identity.Profile, error) {
	if profile.UUID == (identity.UUID{}) {
		name, err := identity.NormalizeProtocolName(profile.ProtocolName)
		if err != nil {
			return identity.Profile{}, err
		}
		uuid, err := identity.RandomProfileUUID()
		if err != nil {
			return identity.Profile{}, err
		}
		profile.UUID = uuid
		profile.ProtocolName = name.Protocol
		profile.NormalizedName = name.Normalized
		if profile.DisplayName == "" {
			profile.DisplayName = name.Protocol
		}
	}
	profile.ID = profile.UUID.String()
	if profile.Status == "" {
		profile.Status = identity.ProfileStatusActive
	}
	if profile.SkinSource == "" {
		profile.SkinSource = "passport"
	}
	propsJSON, err := json.Marshal(profile.ProfileProperties)
	if err != nil {
		return identity.Profile{}, err
	}
	createdFrom := nullString(profile.CreatedFromPassport)
	return scanProfileRow(p.pool.QueryRow(ctx, `
		INSERT INTO profiles (uuid, protocol_name, normalized_name, display_name, status, skin_source, profile_properties, created_from_passport_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8)
		RETURNING `+profileSelectColumns+`
	`, profile.UUID.String(), profile.ProtocolName, profile.NormalizedName, profile.DisplayName, profile.Status, profile.SkinSource, string(propsJSON), createdFrom))
}

func (p *Postgres) BindProfileToPassport(ctx context.Context, profileID string, passportID string, primary bool) (identity.PassportProfile, error) {
	profileID = strings.TrimSpace(profileID)
	passportID = strings.TrimSpace(passportID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.PassportProfile{}, err
	}
	defer tx.Rollback(ctx)
	profile, err := scanProfileRow(tx.QueryRow(ctx, `SELECT `+profileSelectColumns+` FROM profiles WHERE uuid = $1 FOR UPDATE`, profileID))
	if err != nil {
		return identity.PassportProfile{}, err
	}
	passport, err := scanPassportRow(tx.QueryRow(ctx, `SELECT `+passportSelectColumns+` FROM passports WHERE uuid = $1 FOR UPDATE`, passportID))
	if err != nil {
		return identity.PassportProfile{}, err
	}
	if passport.Status == identity.PassportStatusDeleted {
		return identity.PassportProfile{}, fmt.Errorf("passport is deleted")
	}
	var duplicate bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM profile_passport_links l
			JOIN profiles p ON p.uuid = l.profile_id
			WHERE l.passport_id = $1 AND l.profile_id <> $2 AND p.normalized_name = $3
		)
	`, passportID, profileID, profile.NormalizedName).Scan(&duplicate); err != nil {
		return identity.PassportProfile{}, err
	}
	if duplicate {
		return identity.PassportProfile{}, fmt.Errorf("profile protocol name already exists for passport")
	}
	var existingPrimary bool
	if err := tx.QueryRow(ctx, `
		SELECT is_primary
		FROM profile_passport_links
		WHERE profile_id = $1 AND passport_id = $2
	`, profileID, passportID).Scan(&existingPrimary); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return identity.PassportProfile{}, err
	}
	primary = primary || existingPrimary
	if !primary {
		var hasPrimary bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM profile_passport_links WHERE passport_id = $1 AND is_primary = true)`, passportID).Scan(&hasPrimary); err != nil {
			return identity.PassportProfile{}, err
		}
		primary = !hasPrimary
	}
	if primary {
		if _, err := tx.Exec(ctx, `UPDATE profile_passport_links SET is_primary = false WHERE passport_id = $1`, passportID); err != nil {
			return identity.PassportProfile{}, err
		}
	}
	link := identity.ProfilePassportLink{ProfileID: profileID, PassportID: passportID, IsPrimary: primary}
	if err := tx.QueryRow(ctx, `
		INSERT INTO profile_passport_links (profile_id, passport_id, is_primary, linked_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (profile_id, passport_id) DO UPDATE
		SET is_primary = EXCLUDED.is_primary
		RETURNING linked_at
	`, link.ProfileID, link.PassportID, link.IsPrimary).Scan(&link.LinkedAt); err != nil {
		return identity.PassportProfile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.PassportProfile{}, err
	}
	return identity.PassportProfile{Passport: passport, Profile: profile, Link: link}, nil
}

func (p *Postgres) UnbindProfileFromPassport(ctx context.Context, profileID string, passportID string) error {
	profileID = strings.TrimSpace(profileID)
	passportID = strings.TrimSpace(passportID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var passportExists bool
	if err := tx.QueryRow(ctx, `SELECT true FROM passports WHERE uuid = $1 FOR UPDATE`, passportID).Scan(&passportExists); errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("passport not found: %w", ErrNotFound)
	} else if err != nil {
		return err
	}
	var primary bool
	if err := tx.QueryRow(ctx, `
		DELETE FROM profile_passport_links
		WHERE profile_id = $1 AND passport_id = $2
		RETURNING is_primary
	`, profileID, passportID).Scan(&primary); errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("profile link not found: %w", ErrNotFound)
	} else if err != nil {
		return err
	}
	if primary {
		if err := promotePrimaryProfileTx(ctx, tx, passportID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (p *Postgres) UnbindProfile(ctx context.Context, profileID string) error {
	profileID = strings.TrimSpace(profileID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `
		DELETE FROM profile_passport_links
		WHERE profile_id = $1
		RETURNING passport_id, is_primary
	`, profileID)
	if err != nil {
		return err
	}
	var primaryPassportIDs []string
	removed := false
	for rows.Next() {
		removed = true
		var passportID string
		var primary bool
		if err := rows.Scan(&passportID, &primary); err != nil {
			rows.Close()
			return err
		}
		if primary {
			primaryPassportIDs = append(primaryPassportIDs, passportID)
		}
	}
	rows.Close()
	if !removed {
		return fmt.Errorf("profile link not found: %w", ErrNotFound)
	}
	for _, passportID := range primaryPassportIDs {
		if err := promotePrimaryProfileTx(ctx, tx, passportID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func promotePrimaryProfileTx(ctx context.Context, tx pgx.Tx, passportID string) error {
	_, err := tx.Exec(ctx, `
		UPDATE profile_passport_links
		SET is_primary = true
		WHERE (profile_id, passport_id) = (
			SELECT profile_id, passport_id
			FROM profile_passport_links
			WHERE passport_id = $1
			ORDER BY linked_at, profile_id
			LIMIT 1
		)
	`, passportID)
	return err
}

func (p *Postgres) SetPassportStatus(ctx context.Context, id string, status identity.PassportStatus) (identity.Passport, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.Passport{}, err
	}
	defer tx.Rollback(ctx)
	passport, err := scanPassportRow(tx.QueryRow(ctx, `
		UPDATE passports
		SET status = $2, updated_at = now()
		WHERE uuid = $1
		RETURNING `+passportSelectColumns+`
	`, id, status))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Passport{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	if err != nil {
		return identity.Passport{}, err
	}
	if status == identity.PassportStatusDeleted {
		if err := p.cleanupDeletedPassportReferencesTx(ctx, tx, passport.ID); err != nil {
			return identity.Passport{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.Passport{}, err
	}
	return passport, nil
}

func (p *Postgres) cleanupDeletedPassportReferencesTx(ctx context.Context, tx pgx.Tx, passportID string) error {
	passportID = strings.TrimSpace(passportID)
	if passportID == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `DELETE FROM downstream_server_privileged_passports WHERE passport_id = $1`, passportID)
	return err
}

func (p *Postgres) SetProfileStatus(ctx context.Context, id string, status identity.ProfileStatus) (identity.Profile, error) {
	profile, err := scanProfileRow(p.pool.QueryRow(ctx, `
		UPDATE profiles
		SET status = $2, updated_at = now()
		WHERE uuid = $1
		RETURNING `+profileSelectColumns+`
	`, id, status))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	}
	return profile, err
}

func (p *Postgres) UpdateProfileIdentity(ctx context.Context, id string, protocolName string) (identity.Profile, error) {
	name, err := identity.NormalizeProtocolName(protocolName)
	if err != nil {
		return identity.Profile{}, err
	}
	profileID := strings.TrimSpace(id)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.Profile{}, err
	}
	defer tx.Rollback(ctx)
	var profileExists bool
	if err := tx.QueryRow(ctx, `SELECT true FROM profiles WHERE uuid = $1 FOR UPDATE`, profileID).Scan(&profileExists); errors.Is(err, pgx.ErrNoRows) {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	} else if err != nil {
		return identity.Profile{}, err
	}
	passportRows, err := tx.Query(ctx, `
		SELECT p.uuid
		FROM passports p
		JOIN profile_passport_links l ON l.passport_id = p.uuid
		WHERE l.profile_id = $1
		ORDER BY p.uuid
		FOR UPDATE OF p
	`, profileID)
	if err != nil {
		return identity.Profile{}, err
	}
	for passportRows.Next() {
		var passportID string
		if err := passportRows.Scan(&passportID); err != nil {
			passportRows.Close()
			return identity.Profile{}, err
		}
	}
	if err := passportRows.Err(); err != nil {
		passportRows.Close()
		return identity.Profile{}, err
	}
	passportRows.Close()
	var duplicate bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM profile_passport_links target
			JOIN profile_passport_links candidate ON candidate.passport_id = target.passport_id
			JOIN profiles p ON p.uuid = candidate.profile_id
			WHERE target.profile_id = $1
				AND candidate.profile_id <> $1
				AND p.normalized_name = $2
		)
	`, profileID, name.Normalized).Scan(&duplicate); err != nil {
		return identity.Profile{}, err
	}
	if duplicate {
		return identity.Profile{}, fmt.Errorf("profile protocol name already exists for a bound passport")
	}
	profile, err := scanProfileRow(tx.QueryRow(ctx, `
		UPDATE profiles
		SET protocol_name = $2,
			normalized_name = $3,
			display_name = $2,
			updated_at = now()
		WHERE uuid = $1
		RETURNING `+profileSelectColumns+`
	`, profileID, name.Protocol, name.Normalized))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	}
	if err != nil {
		return identity.Profile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.Profile{}, err
	}
	return profile, nil
}

func (p *Postgres) DeletePassport(ctx context.Context, id string) (identity.Passport, error) {
	passportID := strings.TrimSpace(id)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.Passport{}, err
	}
	defer tx.Rollback(ctx)
	passport, err := scanPassportRow(tx.QueryRow(ctx, `SELECT `+passportSelectColumns+` FROM passports WHERE uuid = $1`, passportID))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Passport{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	if err != nil {
		return identity.Passport{}, err
	}
	orphanProfileIDs, err := collectTextColumn(ctx, tx, `
		SELECT link.profile_id
		FROM profile_passport_links link
		WHERE link.passport_id = $1
			AND NOT EXISTS (
				SELECT 1
				FROM profile_passport_links other
				WHERE other.profile_id = link.profile_id AND other.passport_id <> $1
			)
	`, passportID)
	if err != nil {
		return identity.Passport{}, err
	}
	if err := deletePassportDependentsTx(ctx, tx, passportID, orphanProfileIDs); err != nil {
		return identity.Passport{}, err
	}
	if len(orphanProfileIDs) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM profiles WHERE uuid = ANY($1)`, orphanProfileIDs); err != nil {
			return identity.Passport{}, err
		}
	}
	tag, err := tx.Exec(ctx, `DELETE FROM passports WHERE uuid = $1`, passportID)
	if err != nil {
		return identity.Passport{}, err
	}
	if tag.RowsAffected() == 0 {
		return identity.Passport{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.Passport{}, err
	}
	return passport, nil
}

func (p *Postgres) DeleteProfile(ctx context.Context, id string) (identity.Profile, error) {
	profileID := strings.TrimSpace(id)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return identity.Profile{}, err
	}
	defer tx.Rollback(ctx)
	profile, err := scanProfileRow(tx.QueryRow(ctx, `SELECT `+profileSelectColumns+` FROM profiles WHERE uuid = $1`, profileID))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	}
	if err != nil {
		return identity.Profile{}, err
	}
	rows, err := tx.Query(ctx, `SELECT passport_id, is_primary FROM profile_passport_links WHERE profile_id = $1`, profileID)
	if err != nil {
		return identity.Profile{}, err
	}
	var primaryPassportIDs []string
	for rows.Next() {
		var passportID string
		var primary bool
		if err := rows.Scan(&passportID, &primary); err != nil {
			rows.Close()
			return identity.Profile{}, err
		}
		if primary {
			primaryPassportIDs = append(primaryPassportIDs, passportID)
		}
	}
	rows.Close()
	if err := deleteProfileDependentsTx(ctx, tx, profileID); err != nil {
		return identity.Profile{}, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM profiles WHERE uuid = $1`, profileID)
	if err != nil {
		return identity.Profile{}, err
	}
	if tag.RowsAffected() == 0 {
		return identity.Profile{}, fmt.Errorf("profile not found: %w", ErrNotFound)
	}
	for _, passportID := range primaryPassportIDs {
		if err := promotePrimaryProfileTx(ctx, tx, passportID); err != nil {
			return identity.Profile{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return identity.Profile{}, err
	}
	return profile, nil
}

func collectTextColumn(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

func deletePassportDependentsTx(ctx context.Context, tx pgx.Tx, passportID string, profileIDs []string) error {
	if len(profileIDs) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM node_actions WHERE passport_id = $1 OR presence_id IN (SELECT id FROM player_presences WHERE passport_id = $1) OR profile_id = ANY($2) OR uuid = ANY($2)`, passportID, profileIDs); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM player_bans WHERE (scope = 'passport' AND target_id = $1) OR (scope = 'profile' AND target_id = ANY($2))`, passportID, profileIDs); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `DELETE FROM node_actions WHERE passport_id = $1 OR presence_id IN (SELECT id FROM player_presences WHERE passport_id = $1)`, passportID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM player_bans WHERE scope = 'passport' AND target_id = $1`, passportID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM web_sessions WHERE kind = 'player' AND subject_id = $1`, passportID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM portal_login_links WHERE player_id = $1`, passportID); err != nil {
		return err
	}
	return nil
}

func deleteProfileDependentsTx(ctx context.Context, tx pgx.Tx, profileID string) error {
	presenceIDs, err := collectTextColumn(ctx, tx, `SELECT id FROM player_presences WHERE profile_id = $1`, profileID)
	if err != nil {
		return err
	}
	if len(presenceIDs) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM node_actions WHERE profile_id = $1 OR uuid = $1 OR presence_id = ANY($2)`, profileID, presenceIDs); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx, `DELETE FROM node_actions WHERE profile_id = $1 OR uuid = $1`, profileID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE web_sessions SET selected_profile_id = NULL WHERE selected_profile_id = $1`, profileID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM player_bans WHERE scope = 'profile' AND target_id = $1`, profileID)
	return err
}

func (p *Postgres) GetPassportCredential(ctx context.Context, username string) (identity.Passport, PassportCredential, error) {
	passport, err := p.GetPassportByUsername(ctx, username)
	if err != nil {
		return identity.Passport{}, PassportCredential{}, err
	}
	credential, err := scanPassportCredentialRow(p.pool.QueryRow(ctx, `
		SELECT passport_id, password_hash, encrypted_password, password_key_fingerprint, updated_at, failed_attempts, locked_until
		FROM offline_passport_credentials
		WHERE passport_id = $1
	`, passport.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.Passport{}, PassportCredential{}, fmt.Errorf("passport credential not found: %w", ErrNotFound)
	}
	return passport, credential, err
}

func (p *Postgres) RecordPassportLoginFailure(ctx context.Context, passportID string, now time.Time) (PassportCredential, error) {
	passportID = p.resolvePassportIDForCredential(ctx, passportID)
	credential, err := scanPassportCredentialRow(p.pool.QueryRow(ctx, `
		UPDATE offline_passport_credentials
		SET failed_attempts = failed_attempts + 1,
			locked_until = CASE
				WHEN failed_attempts + 1 >= 5 THEN $2::timestamptz + interval '15 minutes'
				ELSE locked_until
			END,
			updated_at = now()
		WHERE passport_id = $1
		RETURNING passport_id, password_hash, encrypted_password, password_key_fingerprint, updated_at, failed_attempts, locked_until
	`, passportID, now.UTC()))
	if errors.Is(err, pgx.ErrNoRows) {
		return PassportCredential{}, fmt.Errorf("passport credential not found: %w", ErrNotFound)
	}
	return credential, err
}

func (p *Postgres) RecordPassportLoginSuccess(ctx context.Context, passportID string) error {
	passportID = p.resolvePassportIDForCredential(ctx, passportID)
	tag, err := p.pool.Exec(ctx, `
		UPDATE offline_passport_credentials
		SET failed_attempts = 0,
			locked_until = NULL,
			updated_at = now()
		WHERE passport_id = $1
	`, passportID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("passport credential not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) RememberPortalAuthCache(ctx context.Context, passportID string, remoteIP string, ttl time.Duration, now time.Time) (PortalAuthCache, error) {
	passportID = strings.TrimSpace(passportID)
	remoteIP = strings.TrimSpace(remoteIP)
	if passportID == "" || remoteIP == "" {
		return PortalAuthCache{}, fmt.Errorf("portal auth cache passport and remote ip are required")
	}
	if ttl <= 0 {
		return PortalAuthCache{}, fmt.Errorf("portal auth cache ttl must be positive")
	}
	usedAt := now.UTC()
	expiresAt := usedAt.Add(ttl)
	cache, err := scanPortalAuthCacheRow(p.pool.QueryRow(ctx, `
		INSERT INTO portal_auth_cache (passport_id, remote_ip, created_at, last_used_at, expires_at)
		VALUES ($1, $2, $3, $3, $4)
		ON CONFLICT (passport_id, remote_ip) DO UPDATE
		SET last_used_at = EXCLUDED.last_used_at,
			expires_at = EXCLUDED.expires_at
		RETURNING passport_id, remote_ip, created_at, last_used_at, expires_at
	`, passportID, remoteIP, usedAt, expiresAt))
	if errors.Is(err, pgx.ErrNoRows) {
		return PortalAuthCache{}, fmt.Errorf("passport not found: %w", ErrNotFound)
	}
	return cache, err
}

func (p *Postgres) UsePortalAuthCache(ctx context.Context, passportID string, remoteIP string, now time.Time) (PortalAuthCache, bool) {
	passportID = strings.TrimSpace(passportID)
	remoteIP = strings.TrimSpace(remoteIP)
	if passportID == "" || remoteIP == "" {
		return PortalAuthCache{}, false
	}
	usedAt := now.UTC()
	_, _ = p.pool.Exec(ctx, `DELETE FROM portal_auth_cache WHERE expires_at <= $1`, usedAt)
	cache, err := scanPortalAuthCacheRow(p.pool.QueryRow(ctx, `
		UPDATE portal_auth_cache
		SET last_used_at = $3
		WHERE passport_id = $1
			AND remote_ip = $2
			AND expires_at > $3
		RETURNING passport_id, remote_ip, created_at, last_used_at, expires_at
	`, passportID, remoteIP, usedAt))
	if err != nil {
		return PortalAuthCache{}, false
	}
	return cache, true
}

func (p *Postgres) RecordPlayerSeen(ctx context.Context, passportID string, profileID string, serverID string, ip string, geo *identity.IPGeo, now time.Time) error {
	passportID = strings.TrimSpace(passportID)
	profileID = strings.TrimSpace(profileID)
	serverID = strings.TrimSpace(serverID)
	ip = strings.TrimSpace(ip)
	geoJSON, err := marshalNullableGeo(geo)
	if err != nil {
		return err
	}
	if passportID == "" && profileID != "" {
		if bindings := p.ListPassportsForProfile(ctx, profileID); len(bindings) == 1 {
			passportID = bindings[0].Passport.ID
		}
	}
	now = now.UTC()
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if passportID != "" {
		if _, err := tx.Exec(ctx, `
			UPDATE passports
			SET last_seen_server_id = $2, last_seen_at = $3, last_seen_ip = $4, last_seen_geo = $5::jsonb, updated_at = now()
			WHERE uuid = $1
		`, passportID, nullString(serverID), now, nullString(ip), geoJSON); err != nil {
			return err
		}
	}
	if profileID != "" {
		if _, err := tx.Exec(ctx, `
			UPDATE profiles
			SET last_seen_server_id = $2, last_seen_at = $3, last_seen_ip = $4, last_seen_geo = $5::jsonb, updated_at = now()
			WHERE uuid = $1
		`, profileID, nullString(serverID), now, nullString(ip), geoJSON); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (p *Postgres) UpdatePassportPassword(ctx context.Context, passportID string, passwordHash string, encryptedPassword string, keyFingerprint string) error {
	passportID = p.resolvePassportIDForCredential(ctx, passportID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE offline_passport_credentials
		SET password_hash = $2,
			encrypted_password = $3,
			password_key_fingerprint = $4,
			failed_attempts = 0,
			locked_until = NULL,
			updated_at = now()
		WHERE passport_id = $1
	`, passportID, passwordHash, encryptedPassword, keyFingerprint)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("passport credential not found: %w", ErrNotFound)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM portal_auth_cache WHERE passport_id = $1`, passportID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (p *Postgres) SetPassportPasswordRecovery(ctx context.Context, passportID string, encryptedPassword string, keyFingerprint string) error {
	passportID = p.resolvePassportIDForCredential(ctx, passportID)
	tag, err := p.pool.Exec(ctx, `
		UPDATE offline_passport_credentials
		SET encrypted_password = $2,
			password_key_fingerprint = $3,
			updated_at = now()
		WHERE passport_id = $1
	`, passportID, encryptedPassword, keyFingerprint)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("passport credential not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) FactoryResetPlayerData(ctx context.Context) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	statements := []string{
		`DELETE FROM web_sessions WHERE kind = 'player'`,
		`DELETE FROM portal_login_links`,
		`DELETE FROM transfer_grants`,
		`DELETE FROM cdn_deliveries`,
		`DELETE FROM player_presences`,
		`DELETE FROM node_actions WHERE passport_id <> '' OR profile_id <> '' OR presence_id <> ''`,
		`DELETE FROM player_bans`,
		`DELETE FROM extension_player_data`,
		`DELETE FROM downstream_server_privileged_passports`,
		`DELETE FROM passport_premium_textures`,
		`DELETE FROM profile_skins`,
		`DELETE FROM passport_skins`,
		`DELETE FROM offline_passport_credentials`,
		`DELETE FROM profile_passport_links`,
		`DELETE FROM profiles`,
		`DELETE FROM passports`,
		`DELETE FROM audit_events
		 WHERE actor_type IN ('player', 'node')
		    OR target_type IN ('player', 'passport', 'profile', 'portal_session', 'extension_data')
		    OR event_type LIKE 'offline.%'
		    OR event_type LIKE 'passport.%'
		    OR event_type LIKE 'profile.%'
		    OR event_type LIKE 'presence.%'
		    OR event_type LIKE 'transfer_grant.%'
		    OR event_type LIKE 'limbo.%'
		    OR event_type LIKE 'portal_link.%'
		    OR event_type LIKE 'portal.target.%'
		    OR event_type LIKE 'player.%'`,
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (p *Postgres) resolvePassportIDForCredential(ctx context.Context, id string) string {
	if _, err := p.GetPassportByID(ctx, id); err == nil {
		return id
	}
	if bindings := p.ListPassportsForProfile(ctx, id); len(bindings) == 1 {
		return bindings[0].Passport.ID
	}
	return id
}

func (p *Postgres) GetOfflinePlayer(ctx context.Context, rawName string) (identity.Player, error) {
	passport, err := p.GetPassportByUsername(ctx, rawName)
	if err != nil {
		return identity.Player{}, err
	}
	profile, err := p.GetPrimaryProfileForPassport(ctx, passport.ID)
	if err != nil {
		return identity.Player{}, err
	}
	return identity.PlayerFromPassportProfile(passport, profile), nil
}

func (p *Postgres) GetPlayerByProtocolName(ctx context.Context, protocolName string) (identity.Player, error) {
	profile, err := p.GetProfileByProtocolName(ctx, protocolName)
	if err != nil {
		return identity.Player{}, err
	}
	passport, err := p.GetPassportForProfile(ctx, profile.ID)
	if err != nil {
		return identity.Player{}, err
	}
	return identity.PlayerFromPassportProfile(passport, profile), nil
}

func (p *Postgres) PremiumNameExists(ctx context.Context, rawName string) bool {
	name, err := identity.NormalizeOfflineName(rawName)
	if err != nil {
		return false
	}
	var exists bool
	err = p.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM passports
			WHERE kind = 'premium' AND lower(username) = $1
		)
	`, name.Normalized).Scan(&exists)
	return err == nil && exists
}

func (p *Postgres) GetPlayerByID(ctx context.Context, id string) (identity.Player, error) {
	if profile, err := p.GetProfileByID(ctx, id); err == nil {
		passport, err := p.GetPassportForProfile(ctx, profile.ID)
		if err != nil {
			return identity.Player{}, err
		}
		return identity.PlayerFromPassportProfile(passport, profile), nil
	}
	passport, err := p.GetPassportByID(ctx, id)
	if err != nil {
		return identity.Player{}, fmt.Errorf("player not found: %w", ErrNotFound)
	}
	profile, err := p.GetPrimaryProfileForPassport(ctx, passport.ID)
	if err != nil {
		return identity.Player{}, err
	}
	return identity.PlayerFromPassportProfile(passport, profile), nil
}

func (p *Postgres) GetOfflineCredential(ctx context.Context, rawName string) (identity.Player, OfflineCredential, error) {
	passport, credential, err := p.GetPassportCredential(ctx, rawName)
	if err != nil {
		return identity.Player{}, OfflineCredential{}, err
	}
	profile, err := p.GetPrimaryProfileForPassport(ctx, passport.ID)
	if err != nil {
		return identity.Player{}, OfflineCredential{}, err
	}
	return identity.PlayerFromPassportProfile(passport, profile), OfflineCredential{
		PlayerID:               credential.PassportID,
		PassportID:             credential.PassportID,
		PasswordHash:           credential.PasswordHash,
		EncryptedPassword:      credential.EncryptedPassword,
		PasswordKeyFingerprint: credential.PasswordKeyFingerprint,
		PasswordUpdatedAt:      credential.PasswordUpdatedAt,
		FailedAttempts:         credential.FailedAttempts,
		LockedUntil:            credential.LockedUntil,
	}, nil
}

func (p *Postgres) RecordOfflineLoginFailure(ctx context.Context, playerID string, now time.Time) (OfflineCredential, error) {
	credential, err := p.RecordPassportLoginFailure(ctx, playerID, now)
	return OfflineCredential{
		PlayerID:               credential.PassportID,
		PassportID:             credential.PassportID,
		PasswordHash:           credential.PasswordHash,
		EncryptedPassword:      credential.EncryptedPassword,
		PasswordKeyFingerprint: credential.PasswordKeyFingerprint,
		PasswordUpdatedAt:      credential.PasswordUpdatedAt,
		FailedAttempts:         credential.FailedAttempts,
		LockedUntil:            credential.LockedUntil,
	}, err
}

func (p *Postgres) RecordOfflineLoginSuccess(ctx context.Context, playerID string) error {
	return p.RecordPassportLoginSuccess(ctx, playerID)
}

func (p *Postgres) ListPlayers(ctx context.Context) []identity.Player {
	profiles := p.ListProfiles(ctx)
	players := make([]identity.Player, 0, len(profiles))
	for _, profile := range profiles {
		passport, err := p.GetPassportForProfile(ctx, profile.ID)
		if err == nil {
			players = append(players, identity.PlayerFromPassportProfile(passport, profile))
		}
	}
	return players
}

func (p *Postgres) SetPlayerLocked(ctx context.Context, id string, locked bool) (identity.Player, error) {
	if passport, err := p.GetPassportByID(ctx, id); err == nil {
		status := identity.PassportStatusActive
		if locked {
			status = identity.PassportStatusLocked
		}
		passport, err = p.SetPassportStatus(ctx, passport.ID, status)
		if err != nil {
			return identity.Player{}, err
		}
		profile, err := p.GetPrimaryProfileForPassport(ctx, passport.ID)
		if err != nil {
			return identity.Player{}, err
		}
		return identity.PlayerFromPassportProfile(passport, profile), nil
	}
	status := identity.ProfileStatusActive
	if locked {
		status = identity.ProfileStatusLocked
	}
	profile, err := p.SetProfileStatus(ctx, id, status)
	if err != nil {
		return identity.Player{}, err
	}
	passport, err := p.GetPassportForProfile(ctx, profile.ID)
	if err != nil {
		return identity.Player{}, err
	}
	return identity.PlayerFromPassportProfile(passport, profile), nil
}

func (p *Postgres) UpdateOfflinePassword(ctx context.Context, id string, passwordHash string, encryptedPassword string, keyFingerprint string) error {
	if _, err := p.GetPassportByID(ctx, id); err != nil {
		bindings := p.ListPassportsForProfile(ctx, id)
		if len(bindings) != 1 {
			return fmt.Errorf("offline credential not found")
		}
		id = bindings[0].Passport.ID
	}
	return p.UpdatePassportPassword(ctx, id, passwordHash, encryptedPassword, keyFingerprint)
}

func (p *Postgres) SaveSession(ctx context.Context, session auth.Session) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO web_sessions (id, kind, subject_id, selected_profile_id, csrf_token_hash, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO UPDATE
		SET kind = EXCLUDED.kind,
			subject_id = EXCLUDED.subject_id,
			selected_profile_id = EXCLUDED.selected_profile_id,
			csrf_token_hash = EXCLUDED.csrf_token_hash,
			expires_at = EXCLUDED.expires_at
	`, session.ID, session.Kind, session.SubjectID, nullString(session.SelectedProfileID), session.CSRFToken, session.CreatedAt, session.ExpiresAt)
	return err
}

func (p *Postgres) GetSession(ctx context.Context, id string) (auth.Session, error) {
	session, err := scanSessionRow(p.pool.QueryRow(ctx, `
		SELECT id, kind, subject_id, selected_profile_id, csrf_token_hash, created_at, expires_at
		FROM web_sessions
		WHERE id = $1
	`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.Session{}, fmt.Errorf("session not found: %w", ErrNotFound)
	}
	return session, err
}

func (p *Postgres) UpdateSession(ctx context.Context, session auth.Session) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE web_sessions
		SET selected_profile_id = $2, csrf_token_hash = $3, expires_at = $4
		WHERE id = $1
	`, session.ID, nullString(session.SelectedProfileID), session.CSRFToken, session.ExpiresAt)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("session not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) DeleteSession(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM web_sessions WHERE id = $1`, id)
	return err
}

func (p *Postgres) SavePortalLink(ctx context.Context, link auth.PortalLink) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO portal_login_links (id, kind, player_id, suggested_profile_id, server_id, issued_by_node_id, token_hash, status, created_at, expires_at, used_at, revoked_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (id) DO UPDATE
		SET status = EXCLUDED.status,
			used_at = EXCLUDED.used_at,
			revoked_at = EXCLUDED.revoked_at
	`, link.ID, link.Kind, link.PlayerID, nullString(link.SuggestedProfileID), nullString(link.ServerID), nullString(link.IssuedByNodeID), link.TokenHash, link.Status, link.CreatedAt, link.ExpiresAt, link.UsedAt, link.RevokedAt)
	return err
}

func (p *Postgres) GetPortalLink(ctx context.Context, tokenHash string) (auth.PortalLink, error) {
	link, err := scanPortalLinkRow(p.pool.QueryRow(ctx, `
		SELECT `+portalLinkSelectColumns+`
		FROM portal_login_links
		WHERE token_hash = $1
	`, tokenHash))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.PortalLink{}, fmt.Errorf("portal link not found: %w", ErrNotFound)
	}
	return link, err
}

func (p *Postgres) ListPortalLinksForPassport(ctx context.Context, passportID string) []auth.PortalLink {
	rows, err := p.pool.Query(ctx, `
		SELECT `+portalLinkSelectColumns+`
		FROM portal_login_links
		WHERE player_id = $1
		ORDER BY created_at DESC
		LIMIT 100
	`, passportID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	links := make([]auth.PortalLink, 0)
	for rows.Next() {
		link, scanErr := scanPortalLinkRow(rows)
		if scanErr == nil {
			links = append(links, link)
		}
	}
	return links
}

func (p *Postgres) MarkPortalLinkUsed(ctx context.Context, tokenHash string, now time.Time) (auth.PortalLink, error) {
	link, err := scanPortalLinkRow(p.pool.QueryRow(ctx, `
		UPDATE portal_login_links
		SET status = $2, used_at = $3
		WHERE token_hash = $1 AND status = $4 AND expires_at > $3
		RETURNING `+portalLinkSelectColumns+`
	`, tokenHash, auth.PortalLinkUsed, now.UTC(), auth.PortalLinkActive))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.PortalLink{}, fmt.Errorf("active portal link not found: %w", ErrNotFound)
	}
	return link, err
}

func (p *Postgres) RevokePortalLink(ctx context.Context, id string, now time.Time) (auth.PortalLink, error) {
	link, err := scanPortalLinkRow(p.pool.QueryRow(ctx, `
		UPDATE portal_login_links
		SET status = $2, revoked_at = $3
		WHERE id = $1 AND status = $4
		RETURNING `+portalLinkSelectColumns+`
	`, id, auth.PortalLinkRevoked, now.UTC(), auth.PortalLinkActive))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.PortalLink{}, fmt.Errorf("active portal link not found: %w", ErrNotFound)
	}
	return link, err
}

func (p *Postgres) AppendAuditEvent(ctx context.Context, event audit.Event) (audit.Event, error) {
	event = normalizeAuditEvent(event)
	details, err := json.Marshal(event.Details)
	if err != nil {
		return audit.Event{}, err
	}
	var id int64
	err = p.pool.QueryRow(ctx, `
		INSERT INTO audit_events (occurred_at, schema_version, category, outcome, source, session_id, correlation_id, actor_type, actor_id, target_type, target_id, event_type, client_ip, client_geo, request_id, path, method, details)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14::jsonb, $15, $16, $17, $18)
		RETURNING id
	`,
		event.Occurred,
		event.SchemaVersion,
		nullString(event.Category),
		nullString(event.Outcome),
		nullString(event.Source),
		nullString(event.SessionID),
		nullString(event.CorrelationID),
		event.ActorType,
		nullString(event.ActorID),
		event.Target,
		nullString(event.TargetID),
		event.Type,
		nullString(detailString(event.Details, "client_ip")),
		detailJSON(event.Details, "client_geo"),
		nullString(detailString(event.Details, "request_id")),
		nullString(detailString(event.Details, "path")),
		nullString(detailString(event.Details, "method")),
		details,
	).Scan(&id)
	if err != nil {
		return audit.Event{}, err
	}
	event.ID = strconv.FormatInt(id, 10)
	return event, nil
}

func (p *Postgres) GetAuditEvent(ctx context.Context, id string) (audit.Event, error) {
	eventID, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
	if err != nil || eventID <= 0 {
		return audit.Event{}, fmt.Errorf("audit event not found: %w", ErrNotFound)
	}
	var event audit.Event
	var details []byte
	err = p.pool.QueryRow(ctx, `
		SELECT id, occurred_at, schema_version, coalesce(category, ''), coalesce(outcome, ''), coalesce(source, ''), coalesce(session_id, ''), coalesce(correlation_id, ''), actor_type, coalesce(actor_id, ''), target_type, coalesce(target_id, ''), event_type, details
		FROM audit_events
		WHERE id = $1
	`, eventID).Scan(&eventID, &event.Occurred, &event.SchemaVersion, &event.Category, &event.Outcome, &event.Source, &event.SessionID, &event.CorrelationID, &event.ActorType, &event.ActorID, &event.Target, &event.TargetID, &event.Type, &details)
	if errors.Is(err, pgx.ErrNoRows) {
		return audit.Event{}, fmt.Errorf("audit event not found: %w", ErrNotFound)
	}
	if err != nil {
		return audit.Event{}, err
	}
	event.ID = strconv.FormatInt(eventID, 10)
	_ = json.Unmarshal(details, &event.Details)
	if event.Details == nil {
		event.Details = map[string]any{}
	}
	event = normalizeAuditEvent(event)
	return event, nil
}

func (p *Postgres) ListAuditEvents(ctx context.Context, limit int) []audit.Event {
	if limit <= 0 {
		limit = 100
	} else if limit > 5000 {
		limit = 5000
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id, occurred_at, schema_version, coalesce(category, ''), coalesce(outcome, ''), coalesce(source, ''), coalesce(session_id, ''), coalesce(correlation_id, ''), actor_type, coalesce(actor_id, ''), target_type, coalesce(target_id, ''), event_type, details
		FROM audit_events
		ORDER BY occurred_at DESC, id DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	events := make([]audit.Event, 0)
	for rows.Next() {
		var event audit.Event
		var id int64
		var details []byte
		if err := rows.Scan(&id, &event.Occurred, &event.SchemaVersion, &event.Category, &event.Outcome, &event.Source, &event.SessionID, &event.CorrelationID, &event.ActorType, &event.ActorID, &event.Target, &event.TargetID, &event.Type, &details); err != nil {
			continue
		}
		event.ID = strconv.FormatInt(id, 10)
		_ = json.Unmarshal(details, &event.Details)
		if event.Details == nil {
			event.Details = map[string]any{}
		}
		events = append(events, normalizeAuditEvent(event))
	}
	return events
}

func (p *Postgres) ListAuditEventsPage(ctx context.Context, query AuditEventQuery) ([]audit.Event, int, error) {
	if query.Page <= 0 {
		query.Page = 1
	}
	if query.PageSize <= 0 {
		query.PageSize = 25
	} else if query.PageSize > 100 {
		query.PageSize = 100
	}
	where, args := auditEventWhere(query)
	var total int
	countSQL := "SELECT count(*) FROM audit_events" + where
	if err := p.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, query.PageSize, (query.Page-1)*query.PageSize)
	rows, err := p.pool.Query(ctx, `
		SELECT id, occurred_at, schema_version, coalesce(category, ''), coalesce(outcome, ''), coalesce(source, ''), coalesce(session_id, ''), coalesce(correlation_id, ''), actor_type, coalesce(actor_id, ''), target_type, coalesce(target_id, ''), event_type, details
		FROM audit_events`+where+`
		ORDER BY occurred_at DESC, id DESC
		LIMIT $`+strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	return scanAuditEventRows(rows), total, nil
}

func auditEventWhere(query AuditEventQuery) (string, []any) {
	where := []string{}
	args := []any{}
	next := func(value any) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args))
	}
	if query.ActorType != "" {
		where = append(where, "actor_type = "+next(query.ActorType))
	}
	if query.TargetType != "" {
		where = append(where, "target_type = "+next(query.TargetType))
	}
	if query.EventType != "" {
		where = append(where, "event_type ILIKE "+next("%"+query.EventType+"%"))
	}
	if query.Since != nil {
		where = append(where, "occurred_at >= "+next(query.Since.UTC()))
	}
	if query.Until != nil {
		where = append(where, "occurred_at <= "+next(query.Until.UTC()))
	}
	related := make([]string, 0, len(query.RelatedIDs))
	for _, id := range query.RelatedIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		placeholder := next(id)
		likePlaceholder := next("%" + id + "%")
		related = append(related, "(actor_id = "+placeholder+" OR target_id = "+placeholder+" OR details::text ILIKE "+likePlaceholder+")")
	}
	if len(related) > 0 {
		where = append(where, "("+strings.Join(related, " OR ")+")")
	}
	if len(where) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(where, " AND "), args
}

func scanAuditEventRows(rows pgx.Rows) []audit.Event {
	events := make([]audit.Event, 0)
	for rows.Next() {
		var event audit.Event
		var id int64
		var details []byte
		if err := rows.Scan(&id, &event.Occurred, &event.SchemaVersion, &event.Category, &event.Outcome, &event.Source, &event.SessionID, &event.CorrelationID, &event.ActorType, &event.ActorID, &event.Target, &event.TargetID, &event.Type, &details); err != nil {
			continue
		}
		event.ID = strconv.FormatInt(id, 10)
		_ = json.Unmarshal(details, &event.Details)
		if event.Details == nil {
			event.Details = map[string]any{}
		}
		events = append(events, normalizeAuditEvent(event))
	}
	return events
}

func normalizeAuditEvent(event audit.Event) audit.Event {
	if event.Occurred.IsZero() {
		event.Occurred = time.Now().UTC()
	} else {
		event.Occurred = event.Occurred.UTC()
	}
	if event.SchemaVersion <= 0 {
		event.SchemaVersion = 1
	}
	if strings.TrimSpace(event.Category) == "" {
		event.Category = audit.CategoryFromType(event.Type)
	}
	if event.Details == nil {
		event.Details = map[string]any{}
	}
	if event.Outcome == "" {
		event.Outcome = detailString(event.Details, "outcome")
	}
	if event.Outcome == "" {
		event.Outcome = inferAuditOutcome(event.Type)
	}
	if event.Source == "" {
		event.Source = detailString(event.Details, "source")
	}
	if event.SessionID == "" {
		event.SessionID = detailString(event.Details, "session_id")
	}
	if event.CorrelationID == "" {
		event.CorrelationID = detailString(event.Details, "correlation_id")
	}
	return event
}

func inferAuditOutcome(eventType string) string {
	eventType = strings.ToLower(eventType)
	switch {
	case strings.Contains(eventType, "failure"), strings.Contains(eventType, "failed"):
		return "failure"
	case strings.Contains(eventType, "reject"), strings.Contains(eventType, "denied"):
		return "rejected"
	default:
		return "success"
	}
}

func (p *Postgres) Create(ctx context.Context, name string, now time.Time) (node.Node, string, error) {
	return p.CreateKind(ctx, name, "downstream_velocity", now)
}

func (p *Postgres) CreateKind(ctx context.Context, name string, kind string, now time.Time) (node.Node, string, error) {
	return p.CreateKindForServer(ctx, name, kind, "", now)
}

func (p *Postgres) CreateKindForServer(ctx context.Context, name string, kind string, serverID string, now time.Time) (node.Node, string, error) {
	if name == "" {
		return node.Node{}, "", fmt.Errorf("node name is required")
	}
	kind = node.NormalizeKind(kind)
	serverID = strings.TrimSpace(serverID)
	if serverID == "" && kind == "downstream_velocity" {
		serverID = "default"
	}
	if kind == "downstream_velocity" {
		var existing string
		err := p.pool.QueryRow(ctx, `
			SELECT id FROM velocity_nodes
			WHERE disabled = false AND mode = 'downstream_velocity' AND server_id = $1
			LIMIT 1
		`, serverID).Scan(&existing)
		if err == nil {
			return node.Node{}, "", fmt.Errorf("downstream server already has a node")
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return node.Node{}, "", err
		}
	}
	token, err := auth.NewOpaqueToken(32)
	if err != nil {
		return node.Node{}, "", err
	}
	id, err := randomID("node")
	if err != nil {
		return node.Node{}, "", err
	}
	n := node.Node{
		ID:               id,
		ServerID:         serverID,
		Mode:             kind,
		Name:             name,
		TokenHash:        auth.HashToken("node", token),
		TokenFingerprint: auth.TokenFingerprint(token),
		RuntimeConfig:    map[string]any{},
		CreatedAt:        now.UTC(),
	}
	n, err = scanNodeRow(p.pool.QueryRow(ctx, `
		INSERT INTO velocity_nodes (id, server_id, mode, name, token_hash, token_fingerprint, disabled, runtime_config, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, false, '{}'::jsonb, $7)
		RETURNING `+nodeSelectColumns+`
	`, n.ID, n.ServerID, n.Mode, n.Name, n.TokenHash, n.TokenFingerprint, n.CreatedAt))
	if err != nil {
		return node.Node{}, "", err
	}
	return n, token, nil
}

func (p *Postgres) Authenticate(ctx context.Context, token string) (node.Node, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+nodeSelectColumns+` FROM velocity_nodes WHERE disabled = false`)
	if err != nil {
		return node.Node{}, err
	}
	defer rows.Close()
	for rows.Next() {
		n, err := scanNodeRow(rows)
		if err == nil && auth.ConstantTimeTokenEqual("node", token, n.TokenHash) {
			return n, nil
		}
	}
	return node.Node{}, fmt.Errorf("node token is invalid")
}

func (p *Postgres) Rotate(ctx context.Context, id string, now time.Time) (node.Node, string, error) {
	token, err := auth.NewOpaqueToken(32)
	if err != nil {
		return node.Node{}, "", err
	}
	n, err := scanNodeRow(p.pool.QueryRow(ctx, `
		UPDATE velocity_nodes
		SET token_hash = $2, token_fingerprint = $3, disabled = false, updated_at = now()
		WHERE id = $1 AND disabled = false
		RETURNING `+nodeSelectColumns+`
	`, id, auth.HashToken("node", token), auth.TokenFingerprint(token)))
	if errors.Is(err, pgx.ErrNoRows) {
		return node.Node{}, "", fmt.Errorf("node not found")
	}
	if err != nil {
		return node.Node{}, "", err
	}
	return n, token, nil
}

func (p *Postgres) Heartbeat(ctx context.Context, token string, metadata node.HeartbeatMetadata, now time.Time) (node.Node, error) {
	n, err := p.Authenticate(ctx, token)
	if err != nil {
		return node.Node{}, err
	}
	now = now.UTC()
	n, err = scanNodeRow(p.pool.QueryRow(ctx, `
		UPDATE velocity_nodes
		SET instance_fingerprint = CASE
				WHEN instance_fingerprint = '' AND trim($3) <> '' THEN trim($3)
				ELSE instance_fingerprint
			END,
			plugin_version = COALESCE(NULLIF(trim($4), ''), plugin_version),
			velocity_version = COALESCE(NULLIF(trim($5), ''), velocity_version),
			last_heartbeat_at = $2,
			updated_at = now()
		WHERE id = $1
		RETURNING `+nodeSelectColumns+`
	`, n.ID, now, metadata.InstanceFingerprint, metadata.PluginVersion, metadata.VelocityVersion))
	return n, err
}

func (p *Postgres) Register(ctx context.Context, registration node.Registration, now time.Time) (node.Node, error) {
	if registration.InstanceFingerprint == "" {
		return node.Node{}, fmt.Errorf("instance fingerprint is required")
	}
	if registration.Name == "" {
		registration.Name = "node-" + registration.InstanceFingerprint[:minInt(8, len(registration.InstanceFingerprint))]
	}
	if registration.Kind != "" {
		registration.Mode = node.NormalizeKind(registration.Kind)
	} else {
		registration.Mode = node.NormalizeKind(registration.Mode)
	}
	registration.ServerID = strings.TrimSpace(registration.ServerID)
	if registration.ServerID == "" && registration.Mode == "downstream_velocity" {
		registration.ServerID = "default"
	}
	var disabled bool
	err := p.pool.QueryRow(ctx, `
		SELECT disabled FROM velocity_nodes WHERE instance_fingerprint = $1
	`, registration.InstanceFingerprint).Scan(&disabled)
	if err == nil && disabled {
		return node.Node{}, fmt.Errorf("node is revoked")
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return node.Node{}, err
	}
	if registration.Mode == "downstream_velocity" {
		var existing string
		err := p.pool.QueryRow(ctx, `
			SELECT id FROM velocity_nodes
			WHERE disabled = false AND mode = 'downstream_velocity' AND server_id = $1 AND instance_fingerprint <> $2
			LIMIT 1
		`, registration.ServerID, registration.InstanceFingerprint).Scan(&existing)
		if err == nil {
			return node.Node{}, fmt.Errorf("downstream server already has a node")
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return node.Node{}, err
		}
	}
	id, err := randomID("node")
	if err != nil {
		return node.Node{}, err
	}
	now = now.UTC()
	n, err := scanNodeRow(p.pool.QueryRow(ctx, `
		INSERT INTO velocity_nodes (
			id, server_id, mode, name, token_hash, token_fingerprint, instance_fingerprint,
			plugin_version, velocity_version, disabled, created_at, last_heartbeat_at
		)
		VALUES ($1, $2, $3, $4, '', $5, $6, $7, $8, false, $9, $9)
		ON CONFLICT (instance_fingerprint) WHERE instance_fingerprint <> '' DO UPDATE
		SET server_id = EXCLUDED.server_id,
			mode = EXCLUDED.mode,
			name = EXCLUDED.name,
			token_fingerprint = EXCLUDED.token_fingerprint,
			plugin_version = EXCLUDED.plugin_version,
			velocity_version = EXCLUDED.velocity_version,
			last_heartbeat_at = EXCLUDED.last_heartbeat_at,
			updated_at = now()
		RETURNING `+nodeSelectColumns+`
	`, id, registration.ServerID, registration.Mode, registration.Name, registration.AccessFingerprint, registration.InstanceFingerprint, registration.PluginVersion, registration.VelocityVersion, now))
	return n, err
}

func (p *Postgres) Get(ctx context.Context, id string) (node.Node, error) {
	n, err := scanNodeRow(p.pool.QueryRow(ctx, `SELECT `+nodeSelectColumns+` FROM velocity_nodes WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return node.Node{}, fmt.Errorf("node not found")
	}
	return n, err
}

func (p *Postgres) Update(ctx context.Context, id string, name string, runtime map[string]any) (node.Node, error) {
	runtimeJSON, err := json.Marshal(node.CloneRuntimeConfig(runtime))
	if err != nil {
		return node.Node{}, err
	}
	n, err := scanNodeRow(p.pool.QueryRow(ctx, `
		UPDATE velocity_nodes
		SET name = COALESCE(NULLIF(trim($2), ''), name),
			runtime_config = $3::jsonb,
			updated_at = now()
		WHERE id = $1
		RETURNING `+nodeSelectColumns+`
	`, id, name, string(runtimeJSON)))
	if errors.Is(err, pgx.ErrNoRows) {
		return node.Node{}, fmt.Errorf("node not found")
	}
	return n, err
}

func (p *Postgres) Delete(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE velocity_nodes
		SET disabled = true, token_hash = '', token_fingerprint = '', updated_at = now()
		WHERE id = $1
	`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("node not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) List(ctx context.Context) []node.Node {
	rows, err := p.pool.Query(ctx, `SELECT `+nodeSelectColumns+` FROM velocity_nodes ORDER BY created_at ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	nodes := make([]node.Node, 0)
	for rows.Next() {
		n, err := scanNodeRow(rows)
		if err == nil {
			nodes = append(nodes, n)
		}
	}
	return nodes
}

func (p *Postgres) ListMojangRoutes(ctx context.Context) []mojang.Route {
	rows, err := p.pool.Query(ctx, `
		SELECT id, kind, url, weight, disabled
		FROM mojang_routes
		ORDER BY created_at ASC
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	routes := make([]mojang.Route, 0)
	for rows.Next() {
		route, err := scanMojangRouteRow(rows)
		if err == nil {
			routes = append(routes, route)
		}
	}
	return routes
}

func (p *Postgres) GetMojangRoute(ctx context.Context, id string) (mojang.Route, error) {
	route, err := scanMojangRouteRow(p.pool.QueryRow(ctx, `
		SELECT id, kind, url, weight, disabled
		FROM mojang_routes
		WHERE id = $1
	`, strings.TrimSpace(id)))
	if errors.Is(err, pgx.ErrNoRows) {
		return mojang.Route{}, fmt.Errorf("mojang route not found: %w", ErrNotFound)
	}
	return route, err
}

func (p *Postgres) UpsertMojangRoute(ctx context.Context, route mojang.Route) (mojang.Route, error) {
	err := p.pool.QueryRow(ctx, `
		INSERT INTO mojang_routes (id, kind, url, weight, disabled)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE
		SET kind = EXCLUDED.kind,
			url = EXCLUDED.url,
			weight = EXCLUDED.weight,
			disabled = EXCLUDED.disabled,
			updated_at = now()
		RETURNING id, kind, url, weight, disabled
	`, route.ID, route.Kind, route.URL, route.Weight, route.Disabled).Scan(
		&route.ID, &route.Kind, &route.URL, &route.Weight, &route.Disabled,
	)
	return route, err
}

func (p *Postgres) DeleteMojangRoute(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM mojang_routes WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("mojang route not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) ListIPGeoSources(ctx context.Context) []IPGeoSource {
	rows, err := p.pool.Query(ctx, `SELECT `+ipGeoSourceSelectColumns+` FROM ip_geo_sources ORDER BY created_at ASC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	sources := make([]IPGeoSource, 0)
	for rows.Next() {
		source, err := scanIPGeoSourceRow(rows)
		if err == nil {
			sources = append(sources, source)
		}
	}
	return sources
}

func (p *Postgres) GetIPGeoSource(ctx context.Context, id string) (IPGeoSource, error) {
	source, err := scanIPGeoSourceRow(p.pool.QueryRow(ctx, `
		SELECT `+ipGeoSourceSelectColumns+`
		FROM ip_geo_sources
		WHERE id = $1
	`, strings.TrimSpace(id)))
	if errors.Is(err, pgx.ErrNoRows) {
		return IPGeoSource{}, fmt.Errorf("IP geolocation source not found: %w", ErrNotFound)
	}
	return source, err
}

func (p *Postgres) UpsertIPGeoSource(ctx context.Context, source IPGeoSource) (IPGeoSource, error) {
	fields := append([]string{}, source.Fields...)
	return scanIPGeoSourceRow(p.pool.QueryRow(ctx, `
		INSERT INTO ip_geo_sources (
			id, catalog_id, name, source_type, format, data_family, source_url, github_repository, asset_pattern, homepage, license,
			enabled, weight, auto_update, update_interval_hours, storage_filename, original_filename,
			content_type, sha256, size_bytes, version, etag, last_modified, status, last_error, fields,
			supports_ipv4, supports_ipv6, last_checked_at, last_updated_at, next_check_at, created_at, updated_at
		)
		VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
			$12, $13, $14, $15, $16, $17,
			$18, $19, $20, $21, $22, $23, $24, $25, $26,
			$27, $28, $29, $30, $31, COALESCE(NULLIF($32, '0001-01-01 00:00:00+00'::timestamptz), now()), now()
		)
		ON CONFLICT (id) DO UPDATE SET
			catalog_id = EXCLUDED.catalog_id,
			name = EXCLUDED.name,
			source_type = EXCLUDED.source_type,
			format = EXCLUDED.format,
			data_family = EXCLUDED.data_family,
			source_url = EXCLUDED.source_url,
			github_repository = EXCLUDED.github_repository,
			asset_pattern = EXCLUDED.asset_pattern,
			homepage = EXCLUDED.homepage,
			license = EXCLUDED.license,
			enabled = EXCLUDED.enabled,
			weight = EXCLUDED.weight,
			auto_update = EXCLUDED.auto_update,
			update_interval_hours = EXCLUDED.update_interval_hours,
			storage_filename = EXCLUDED.storage_filename,
			original_filename = EXCLUDED.original_filename,
			content_type = EXCLUDED.content_type,
			sha256 = EXCLUDED.sha256,
			size_bytes = EXCLUDED.size_bytes,
			version = EXCLUDED.version,
			etag = EXCLUDED.etag,
			last_modified = EXCLUDED.last_modified,
			status = EXCLUDED.status,
			last_error = EXCLUDED.last_error,
			fields = EXCLUDED.fields,
			supports_ipv4 = EXCLUDED.supports_ipv4,
			supports_ipv6 = EXCLUDED.supports_ipv6,
			last_checked_at = EXCLUDED.last_checked_at,
			last_updated_at = EXCLUDED.last_updated_at,
			next_check_at = EXCLUDED.next_check_at,
			updated_at = now()
		RETURNING `+ipGeoSourceSelectColumns+`
	`,
		source.ID, source.CatalogID, source.Name, source.Type, source.Format, source.DataFamily, source.SourceURL, source.GitHubRepository, source.AssetPattern, source.Homepage, source.License,
		source.Enabled, source.Weight, source.AutoUpdate, source.UpdateIntervalHours, source.StorageFilename, source.OriginalFilename,
		source.ContentType, source.SHA256, source.SizeBytes, source.Version, source.ETag, source.LastModified, source.Status, source.LastError, fields,
		source.SupportsIPv4, source.SupportsIPv6, source.LastCheckedAt, source.LastUpdatedAt, source.NextCheckAt, source.CreatedAt,
	))
}

func (p *Postgres) DeleteIPGeoSource(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM ip_geo_sources WHERE id = $1`, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("IP geolocation source not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) ListCDNAssets(ctx context.Context) []CDNAsset {
	rows, err := p.pool.Query(ctx, `SELECT `+cdnAssetSelectColumns+` FROM cdn_assets ORDER BY lower(name), created_at`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	assets := make([]CDNAsset, 0)
	for rows.Next() {
		asset, err := scanCDNAssetRow(rows)
		if err == nil {
			assets = append(assets, asset)
		}
	}
	return assets
}

func (p *Postgres) GetCDNAsset(ctx context.Context, id string) (CDNAsset, error) {
	asset, err := scanCDNAssetRow(p.pool.QueryRow(ctx, `SELECT `+cdnAssetSelectColumns+` FROM cdn_assets WHERE id = $1`, strings.TrimSpace(id)))
	if errors.Is(err, pgx.ErrNoRows) {
		return CDNAsset{}, fmt.Errorf("CDN asset not found: %w", ErrNotFound)
	}
	return asset, err
}

func (p *Postgres) UpsertCDNAsset(ctx context.Context, asset CDNAsset) (CDNAsset, error) {
	asset.ID = strings.TrimSpace(asset.ID)
	if asset.ID == "" {
		return CDNAsset{}, fmt.Errorf("CDN asset id is required")
	}
	if asset.CreatedAt.IsZero() {
		asset.CreatedAt = time.Now().UTC()
	}
	return scanCDNAssetRow(p.pool.QueryRow(ctx, `
		INSERT INTO cdn_assets (id, name, filename, content_type, storage_filename, size_bytes, sha1, sha256, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			filename = EXCLUDED.filename,
			content_type = EXCLUDED.content_type,
			storage_filename = EXCLUDED.storage_filename,
			size_bytes = EXCLUDED.size_bytes,
			sha1 = EXCLUDED.sha1,
			sha256 = EXCLUDED.sha256,
			updated_at = now()
		RETURNING `+cdnAssetSelectColumns+`
	`, asset.ID, asset.Name, asset.Filename, asset.ContentType, asset.StorageFilename, asset.SizeBytes, asset.SHA1, asset.SHA256, asset.CreatedAt.UTC()))
}

func (p *Postgres) DeleteCDNAsset(ctx context.Context, id string, reason string, now time.Time) (int, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	id = strings.TrimSpace(id)
	now = now.UTC()
	cancelTag, err := tx.Exec(ctx, `
		UPDATE cdn_deliveries
		SET status = 'cancelled', last_error = $2, completed_at = $3, updated_at = now()
		WHERE asset_id = $1 AND status IN ('reserved', 'started')
	`, id, reason, now)
	if err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM cdn_assets WHERE id = $1`, id)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, fmt.Errorf("CDN asset not found: %w", ErrNotFound)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return int(cancelTag.RowsAffected()), nil
}

func (p *Postgres) GetCDNNodeStatus(ctx context.Context, nodeID string) (CDNNodeStatus, error) {
	status, err := scanCDNNodeStatusRow(p.pool.QueryRow(ctx, `SELECT `+cdnNodeStatusSelectColumns+` FROM cdn_node_status WHERE node_id = $1`, strings.TrimSpace(nodeID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return CDNNodeStatus{}, fmt.Errorf("CDN node status not found: %w", ErrNotFound)
	}
	return status, err
}

func (p *Postgres) UpsertCDNNodeStatus(ctx context.Context, status CDNNodeStatus) (CDNNodeStatus, error) {
	status.NodeID = strings.TrimSpace(status.NodeID)
	if status.NodeID == "" {
		return CDNNodeStatus{}, fmt.Errorf("CDN node id is required")
	}
	if status.ReportedAt.IsZero() {
		status.ReportedAt = time.Now().UTC()
	}
	geoJSON, err := marshalNullableGeo(status.Geo)
	if err != nil {
		return CDNNodeStatus{}, err
	}
	return scanCDNNodeStatusRow(p.pool.QueryRow(ctx, `
		INSERT INTO cdn_node_status (
			node_id, observed_ip, geo, manifest_revision, cached_assets, cached_asset_ids, cached_bytes, active_transfers,
			active_delivery_ids, egress_bytes_per_second, completed_transfers, failed_transfers, last_sync_at, last_sync_error,
			reachable, probe_latency_millis, probe_error, last_probe_at, reported_at, updated_at
		)
		VALUES ($1, $2, $3::jsonb, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, now())
		ON CONFLICT (node_id) DO UPDATE SET
			observed_ip = EXCLUDED.observed_ip,
			geo = EXCLUDED.geo,
			manifest_revision = EXCLUDED.manifest_revision,
			cached_assets = EXCLUDED.cached_assets,
			cached_asset_ids = EXCLUDED.cached_asset_ids,
			cached_bytes = EXCLUDED.cached_bytes,
			active_transfers = EXCLUDED.active_transfers,
			active_delivery_ids = EXCLUDED.active_delivery_ids,
			egress_bytes_per_second = EXCLUDED.egress_bytes_per_second,
			completed_transfers = EXCLUDED.completed_transfers,
			failed_transfers = EXCLUDED.failed_transfers,
			last_sync_at = EXCLUDED.last_sync_at,
			last_sync_error = EXCLUDED.last_sync_error,
			reachable = EXCLUDED.reachable,
			probe_latency_millis = EXCLUDED.probe_latency_millis,
			probe_error = EXCLUDED.probe_error,
			last_probe_at = EXCLUDED.last_probe_at,
			reported_at = EXCLUDED.reported_at,
			updated_at = now()
		RETURNING `+cdnNodeStatusSelectColumns+`
	`, status.NodeID, status.ObservedIP, geoJSON, status.ManifestRevision, maxInt(status.CachedAssets, 0), status.CachedAssetIDs, maxInt64(status.CachedBytes, 0), maxInt(status.ActiveTransfers, 0), status.ActiveDeliveryIDs,
		maxInt64(status.EgressBytesPerSecond, 0), maxInt64(status.CompletedTransfers, 0), maxInt64(status.FailedTransfers, 0), status.LastSyncAt, status.LastSyncError,
		status.Reachable, maxInt64(status.ProbeLatencyMillis, 0), status.ProbeError, status.LastProbeAt, status.ReportedAt.UTC()))
}

func (p *Postgres) UpdateCDNNodeProbeStatus(ctx context.Context, nodeID string, reachable bool, latencyMillis int64, probeError string, probedAt time.Time) (CDNNodeStatus, error) {
	status, err := scanCDNNodeStatusRow(p.pool.QueryRow(ctx, `
		UPDATE cdn_node_status
		SET reachable = $2,
			probe_latency_millis = $3,
			probe_error = $4,
			last_probe_at = $5,
			updated_at = now()
		WHERE node_id = $1
		RETURNING `+cdnNodeStatusSelectColumns+`
	`, strings.TrimSpace(nodeID), reachable, maxInt64(latencyMillis, 0), probeError, probedAt.UTC()))
	if errors.Is(err, pgx.ErrNoRows) {
		return CDNNodeStatus{}, fmt.Errorf("CDN node status not found: %w", ErrNotFound)
	}
	return status, err
}

func (p *Postgres) DeleteCDNNodeStatus(ctx context.Context, nodeID string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM cdn_node_status WHERE node_id = $1`, strings.TrimSpace(nodeID))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("CDN node status not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) ListCDNDeliveries(ctx context.Context, nodeID string, limit int) []CDNDelivery {
	query := `SELECT ` + cdnDeliverySelectColumns + ` FROM cdn_deliveries`
	args := []any{}
	if strings.TrimSpace(nodeID) != "" {
		query += ` WHERE node_id = $1`
		args = append(args, strings.TrimSpace(nodeID))
	}
	query += ` ORDER BY created_at DESC`
	if limit > 0 {
		args = append(args, limit)
		query += fmt.Sprintf(` LIMIT $%d`, len(args))
	}
	rows, err := p.pool.Query(ctx, query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	deliveries := make([]CDNDelivery, 0)
	for rows.Next() {
		delivery, err := scanCDNDeliveryRow(rows)
		if err == nil {
			deliveries = append(deliveries, delivery)
		}
	}
	return deliveries
}

func (p *Postgres) CountActiveCDNDeliveries(ctx context.Context, nodeID string, now time.Time, reservedAfter time.Time) int {
	var count int
	err := p.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM cdn_deliveries
		WHERE node_id = $1
		  AND expires_at > $2
		  AND (status = 'started' OR (status = 'reserved' AND created_at > $3))
	`, strings.TrimSpace(nodeID), now.UTC(), reservedAfter.UTC()).Scan(&count)
	if err != nil {
		return 0
	}
	return count
}

func (p *Postgres) GetCDNDelivery(ctx context.Context, id string) (CDNDelivery, error) {
	delivery, err := scanCDNDeliveryRow(p.pool.QueryRow(ctx, `SELECT `+cdnDeliverySelectColumns+` FROM cdn_deliveries WHERE id = $1`, strings.TrimSpace(id)))
	if errors.Is(err, pgx.ErrNoRows) {
		return CDNDelivery{}, fmt.Errorf("CDN delivery not found: %w", ErrNotFound)
	}
	return delivery, err
}

func (p *Postgres) UpsertCDNDelivery(ctx context.Context, delivery CDNDelivery) (CDNDelivery, error) {
	delivery.ID = strings.TrimSpace(delivery.ID)
	if delivery.ID == "" {
		return CDNDelivery{}, fmt.Errorf("CDN delivery id is required")
	}
	if delivery.CreatedAt.IsZero() {
		delivery.CreatedAt = time.Now().UTC()
	}
	if delivery.ExpiresAt.IsZero() {
		delivery.ExpiresAt = delivery.CreatedAt.Add(15 * time.Minute)
	}
	geoJSON, err := marshalNullableGeo(delivery.PlayerGeo)
	if err != nil {
		return CDNDelivery{}, err
	}
	return scanCDNDeliveryRow(p.pool.QueryRow(ctx, `
		INSERT INTO cdn_deliveries (
			id, asset_id, node_id, passport_id, profile_id, server_id, player_ip, player_geo,
			status, client_status, bytes_delivered, last_error, created_at, expires_at, started_at, completed_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12, $13, $14, $15, $16, now())
		ON CONFLICT (id) DO UPDATE SET
			asset_id = EXCLUDED.asset_id,
			node_id = EXCLUDED.node_id,
			passport_id = EXCLUDED.passport_id,
			profile_id = EXCLUDED.profile_id,
			server_id = EXCLUDED.server_id,
			player_ip = EXCLUDED.player_ip,
			player_geo = EXCLUDED.player_geo,
			status = EXCLUDED.status,
			client_status = EXCLUDED.client_status,
			bytes_delivered = EXCLUDED.bytes_delivered,
			last_error = EXCLUDED.last_error,
			expires_at = EXCLUDED.expires_at,
			started_at = EXCLUDED.started_at,
			completed_at = EXCLUDED.completed_at,
			updated_at = now()
		RETURNING `+cdnDeliverySelectColumns+`
	`, delivery.ID, delivery.AssetID, delivery.NodeID, delivery.PassportID, delivery.ProfileID, delivery.ServerID, delivery.PlayerIP, geoJSON,
		delivery.Status, delivery.ClientStatus, maxInt64(delivery.BytesDelivered, 0), delivery.LastError, delivery.CreatedAt.UTC(), delivery.ExpiresAt.UTC(), delivery.StartedAt, delivery.CompletedAt))
}

func (p *Postgres) ReserveCDNDelivery(ctx context.Context, delivery CDNDelivery, maxConcurrent int, reportedActive int, reservedAfter time.Time) (CDNDelivery, bool, error) {
	delivery.ID = strings.TrimSpace(delivery.ID)
	delivery.NodeID = strings.TrimSpace(delivery.NodeID)
	if delivery.ID == "" || delivery.NodeID == "" {
		return CDNDelivery{}, false, fmt.Errorf("CDN delivery id and node id are required")
	}
	if delivery.CreatedAt.IsZero() {
		delivery.CreatedAt = time.Now().UTC()
	}
	if delivery.ExpiresAt.IsZero() {
		delivery.ExpiresAt = delivery.CreatedAt.Add(15 * time.Minute)
	}
	geoJSON, err := marshalNullableGeo(delivery.PlayerGeo)
	if err != nil {
		return CDNDelivery{}, false, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return CDNDelivery{}, false, err
	}
	defer tx.Rollback(ctx)
	if maxConcurrent > 0 {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, delivery.NodeID); err != nil {
			return CDNDelivery{}, false, err
		}
		var assigned int
		if err := tx.QueryRow(ctx, `
			SELECT count(*)
			FROM cdn_deliveries
			WHERE node_id = $1
			  AND expires_at > $2
			  AND (status = 'started' OR (status = 'reserved' AND created_at > $3))
		`, delivery.NodeID, delivery.CreatedAt.UTC(), reservedAfter.UTC()).Scan(&assigned); err != nil {
			return CDNDelivery{}, false, err
		}
		if maxInt(assigned, reportedActive) >= maxConcurrent {
			return CDNDelivery{}, false, nil
		}
	}
	delivery, err = scanCDNDeliveryRow(tx.QueryRow(ctx, `
		INSERT INTO cdn_deliveries (
			id, asset_id, node_id, passport_id, profile_id, server_id, player_ip, player_geo,
			status, client_status, bytes_delivered, last_error, created_at, expires_at, started_at, completed_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12, $13, $14, $15, $16, now())
		RETURNING `+cdnDeliverySelectColumns+`
	`, delivery.ID, delivery.AssetID, delivery.NodeID, delivery.PassportID, delivery.ProfileID, delivery.ServerID, delivery.PlayerIP, geoJSON,
		delivery.Status, delivery.ClientStatus, maxInt64(delivery.BytesDelivered, 0), delivery.LastError, delivery.CreatedAt.UTC(), delivery.ExpiresAt.UTC(), delivery.StartedAt, delivery.CompletedAt))
	if err != nil {
		return CDNDelivery{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CDNDelivery{}, false, err
	}
	return delivery, true, nil
}

func (p *Postgres) ExpireCDNDeliveries(ctx context.Context, now time.Time, reason string) int {
	now = now.UTC()
	tag, err := p.pool.Exec(ctx, `
		UPDATE cdn_deliveries
		SET status = 'expired', last_error = $2, completed_at = $1, updated_at = now()
		WHERE expires_at <= $1 AND status IN ('reserved', 'started')
	`, now, reason)
	if err != nil {
		return 0
	}
	return int(tag.RowsAffected())
}

func (p *Postgres) DeleteCDNDeliveriesBefore(ctx context.Context, before time.Time) int {
	tag, err := p.pool.Exec(ctx, `DELETE FROM cdn_deliveries WHERE created_at < $1`, before.UTC())
	if err != nil {
		return 0
	}
	return int(tag.RowsAffected())
}

func (p *Postgres) GetSystemSetting(ctx context.Context, key string) (map[string]any, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("system setting not found: %w", ErrNotFound)
	}
	var raw []byte
	err := p.pool.QueryRow(ctx, `SELECT value FROM system_settings WHERE key = $1`, key).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("system setting not found: %w", ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	if value == nil {
		value = map[string]any{}
	}
	return value, nil
}

func (p *Postgres) GetOrCreateSystemSetting(ctx context.Context, key string, value map[string]any) (map[string]any, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("system setting key is required")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO system_settings (key, value, updated_at)
		VALUES ($1, $2::jsonb, now())
		ON CONFLICT (key) DO NOTHING
	`, key, raw); err != nil {
		return nil, err
	}
	var selected []byte
	if err := tx.QueryRow(ctx, `SELECT value FROM system_settings WHERE key = $1`, key).Scan(&selected); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(selected, &result); err != nil {
		return nil, err
	}
	if result == nil {
		result = map[string]any{}
	}
	return result, nil
}

func (p *Postgres) SetSystemSetting(ctx context.Context, key string, value map[string]any) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("system setting key is required")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = p.pool.Exec(ctx, `
		INSERT INTO system_settings (key, value, updated_at)
		VALUES ($1, $2::jsonb, now())
		ON CONFLICT (key) DO UPDATE
		SET value = EXCLUDED.value, updated_at = now()
	`, key, raw)
	return err
}

func (p *Postgres) ListProfilePresences(ctx context.Context, profileID string) []PlayerPresence {
	return p.listPresences(ctx, "profile_id = $1", strings.TrimSpace(profileID))
}

func (p *Postgres) ListPassportPresences(ctx context.Context, passportID string) []PlayerPresence {
	return p.listPresences(ctx, "passport_id = $1", strings.TrimSpace(passportID))
}

func (p *Postgres) ListActivePresences(ctx context.Context, limit int) []PlayerPresence {
	if limit <= 0 {
		limit = 500
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id, passport_id, profile_id, server_id, node_id, protocol_name, uuid, remote_addr, connected_at, last_seen_at, ended_at, coalesce(end_reason, '')
		FROM player_presences
		WHERE ended_at IS NULL
		ORDER BY last_seen_at ASC, connected_at ASC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []PlayerPresence{}
	for rows.Next() {
		presence, err := scanPresenceRow(rows)
		if err == nil {
			out = append(out, presence)
		}
	}
	return out
}

func (p *Postgres) CountActivePresencesForServer(ctx context.Context, serverID string) int {
	var count int
	err := p.pool.QueryRow(ctx, `SELECT count(*) FROM player_presences WHERE server_id = $1 AND ended_at IS NULL`, strings.TrimSpace(serverID)).Scan(&count)
	if err != nil {
		return 0
	}
	return count
}

func (p *Postgres) listPresences(ctx context.Context, where string, arg string) []PlayerPresence {
	rows, err := p.pool.Query(ctx, `
		SELECT id, passport_id, profile_id, server_id, node_id, protocol_name, uuid, remote_addr, connected_at, last_seen_at, ended_at, coalesce(end_reason, '')
		FROM player_presences
		WHERE ended_at IS NULL AND `+where+`
		ORDER BY connected_at DESC
	`, arg)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []PlayerPresence{}
	for rows.Next() {
		presence, err := scanPresenceRow(rows)
		if err == nil {
			out = append(out, presence)
		}
	}
	return out
}

func (p *Postgres) UpsertPresence(ctx context.Context, presence PlayerPresence) (PlayerPresence, error) {
	if strings.TrimSpace(presence.ID) == "" {
		id, err := randomID("presence")
		if err != nil {
			return PlayerPresence{}, err
		}
		presence.ID = id
	}
	now := time.Now().UTC()
	if presence.ConnectedAt.IsZero() {
		presence.ConnectedAt = now
	}
	if presence.LastSeenAt.IsZero() {
		presence.LastSeenAt = now
	}
	return scanPresenceRow(p.pool.QueryRow(ctx, `
		INSERT INTO player_presences (id, passport_id, profile_id, server_id, node_id, protocol_name, uuid, remote_addr, connected_at, last_seen_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id, passport_id, profile_id, server_id, node_id, protocol_name, uuid, remote_addr, connected_at, last_seen_at, ended_at, coalesce(end_reason, '')
	`, presence.ID, presence.PassportID, presence.ProfileID, presence.ServerID, presence.NodeID, presence.ProtocolName, presence.UUID, presence.RemoteAddr, presence.ConnectedAt, presence.LastSeenAt))
}

func (p *Postgres) EndPresence(ctx context.Context, id string, reason string, endedAt time.Time) (PlayerPresence, error) {
	presence, err := scanPresenceRow(p.pool.QueryRow(ctx, `
		UPDATE player_presences
		SET ended_at = $2, end_reason = $3
		WHERE id = $1 AND ended_at IS NULL
		RETURNING id, passport_id, profile_id, server_id, node_id, protocol_name, uuid, remote_addr, connected_at, last_seen_at, ended_at, coalesce(end_reason, '')
	`, strings.TrimSpace(id), endedAt.UTC(), strings.TrimSpace(reason)))
	if errors.Is(err, pgx.ErrNoRows) {
		return PlayerPresence{}, fmt.Errorf("presence not found: %w", ErrNotFound)
	}
	return presence, err
}

func (p *Postgres) EndProfilePresences(ctx context.Context, profileID string, reason string, endedAt time.Time) int {
	return p.endPresences(ctx, "profile_id = $1", strings.TrimSpace(profileID), reason, endedAt)
}

func (p *Postgres) EndPassportPresences(ctx context.Context, passportID string, reason string, endedAt time.Time) int {
	return p.endPresences(ctx, "passport_id = $1", strings.TrimSpace(passportID), reason, endedAt)
}

func (p *Postgres) endPresences(ctx context.Context, where string, arg string, reason string, endedAt time.Time) int {
	tag, err := p.pool.Exec(ctx, `UPDATE player_presences SET ended_at = $2, end_reason = $3 WHERE ended_at IS NULL AND `+where, arg, endedAt.UTC(), strings.TrimSpace(reason))
	if err != nil {
		return 0
	}
	return int(tag.RowsAffected())
}

func (p *Postgres) EnqueueNodeAction(ctx context.Context, action NodeAction) (NodeAction, error) {
	if strings.TrimSpace(action.NodeID) == "" {
		return NodeAction{}, fmt.Errorf("node action node id is required")
	}
	if strings.TrimSpace(action.ID) == "" {
		id, err := randomID("node-action")
		if err != nil {
			return NodeAction{}, err
		}
		action.ID = id
	}
	if action.Type == "" {
		action.Type = NodeActionDisconnect
	}
	if action.CreatedAt.IsZero() {
		action.CreatedAt = time.Now().UTC()
	}
	return scanNodeActionRow(p.pool.QueryRow(ctx, `
		INSERT INTO node_actions (id, node_id, action_type, presence_id, passport_id, profile_id, uuid, protocol_name, reason, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id, node_id, action_type, presence_id, passport_id, profile_id, uuid, protocol_name, reason, created_at, expires_at, acked_at
	`, action.ID, action.NodeID, action.Type, action.PresenceID, action.PassportID, action.ProfileID, action.UUID, action.ProtocolName, action.Reason, action.CreatedAt.UTC(), action.ExpiresAt))
}

func (p *Postgres) ListPendingNodeActions(ctx context.Context, nodeID string, now time.Time, limit int) []NodeAction {
	nodeID = strings.TrimSpace(nodeID)
	if limit <= 0 {
		limit = 50
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id, node_id, action_type, presence_id, passport_id, profile_id, uuid, protocol_name, reason, created_at, expires_at, acked_at
		FROM node_actions
		WHERE node_id = $1
		  AND acked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > $2)
		ORDER BY created_at ASC
		LIMIT $3
	`, nodeID, now.UTC(), limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []NodeAction{}
	for rows.Next() {
		action, err := scanNodeActionRow(rows)
		if err == nil {
			out = append(out, action)
		}
	}
	return out
}

func (p *Postgres) AckNodeActions(ctx context.Context, nodeID string, ids []string, now time.Time) int {
	nodeID = strings.TrimSpace(nodeID)
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			clean = append(clean, trimmed)
		}
	}
	if nodeID == "" || len(clean) == 0 {
		return 0
	}
	tag, err := p.pool.Exec(ctx, `
		UPDATE node_actions
		SET acked_at = $3
		WHERE node_id = $1 AND id = ANY($2) AND acked_at IS NULL
	`, nodeID, clean, now.UTC())
	if err != nil {
		return 0
	}
	return int(tag.RowsAffected())
}

func (p *Postgres) ListBans(ctx context.Context, scope BanScope, targetID string, includeInactive bool, now time.Time) []PlayerBan {
	where := "scope = $1 AND target_id = $2"
	args := []any{scope, strings.TrimSpace(targetID)}
	if !includeInactive {
		where += " AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > $3)"
		args = append(args, now.UTC())
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id, scope, target_id, reason, created_by, created_at, expires_at, coalesce(revoked_by, ''), revoked_at, coalesce(revoke_reason, '')
		FROM player_bans
		WHERE `+where+`
		ORDER BY created_at DESC
	`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []PlayerBan{}
	for rows.Next() {
		ban, err := scanBanRow(rows)
		if err == nil {
			out = append(out, ban)
		}
	}
	return out
}

func (p *Postgres) CreateBan(ctx context.Context, ban PlayerBan) (PlayerBan, error) {
	if strings.TrimSpace(ban.ID) == "" {
		id, err := randomID("ban")
		if err != nil {
			return PlayerBan{}, err
		}
		ban.ID = id
	}
	if ban.CreatedAt.IsZero() {
		ban.CreatedAt = time.Now().UTC()
	}
	return scanBanRow(p.pool.QueryRow(ctx, `
		INSERT INTO player_bans (id, scope, target_id, reason, created_by, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, scope, target_id, reason, created_by, created_at, expires_at, coalesce(revoked_by, ''), revoked_at, coalesce(revoke_reason, '')
	`, ban.ID, ban.Scope, ban.TargetID, ban.Reason, ban.CreatedBy, ban.CreatedAt, ban.ExpiresAt))
}

func (p *Postgres) GetBan(ctx context.Context, id string) (PlayerBan, error) {
	ban, err := scanBanRow(p.pool.QueryRow(ctx, `
		SELECT id, scope, target_id, reason, created_by, created_at, expires_at, coalesce(revoked_by, ''), revoked_at, coalesce(revoke_reason, '')
		FROM player_bans
		WHERE id = $1
	`, strings.TrimSpace(id)))
	if errors.Is(err, pgx.ErrNoRows) {
		return PlayerBan{}, fmt.Errorf("ban not found: %w", ErrNotFound)
	}
	return ban, err
}

func (p *Postgres) ExtendBan(ctx context.Context, id string, expiresAt time.Time) (PlayerBan, error) {
	ban, err := scanBanRow(p.pool.QueryRow(ctx, `
		UPDATE player_bans
		SET expires_at = $2
		WHERE id = $1 AND revoked_at IS NULL
		RETURNING id, scope, target_id, reason, created_by, created_at, expires_at, coalesce(revoked_by, ''), revoked_at, coalesce(revoke_reason, '')
	`, strings.TrimSpace(id), expiresAt.UTC()))
	if errors.Is(err, pgx.ErrNoRows) {
		return PlayerBan{}, fmt.Errorf("ban not found: %w", ErrNotFound)
	}
	return ban, err
}

func (p *Postgres) RevokeBan(ctx context.Context, id string, revokedBy string, reason string, now time.Time) (PlayerBan, error) {
	ban, err := scanBanRow(p.pool.QueryRow(ctx, `
		UPDATE player_bans
		SET revoked_by = $2, revoked_at = $3, revoke_reason = $4
		WHERE id = $1 AND revoked_at IS NULL
		RETURNING id, scope, target_id, reason, created_by, created_at, expires_at, coalesce(revoked_by, ''), revoked_at, coalesce(revoke_reason, '')
	`, strings.TrimSpace(id), strings.TrimSpace(revokedBy), now.UTC(), strings.TrimSpace(reason)))
	if errors.Is(err, pgx.ErrNoRows) {
		return PlayerBan{}, fmt.Errorf("ban not found: %w", ErrNotFound)
	}
	return ban, err
}

func (p *Postgres) ActiveBanFor(ctx context.Context, passportID string, profileID string, now time.Time) (PlayerBan, bool) {
	row := p.pool.QueryRow(ctx, `
		SELECT id, scope, target_id, reason, created_by, created_at, expires_at, coalesce(revoked_by, ''), revoked_at, coalesce(revoke_reason, '')
		FROM player_bans
		WHERE revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > $3)
		  AND ((scope = 'passport' AND target_id = $1) OR (scope = 'profile' AND target_id = $2))
		ORDER BY CASE WHEN scope = 'passport' THEN 0 ELSE 1 END, created_at DESC
		LIMIT 1
	`, strings.TrimSpace(passportID), strings.TrimSpace(profileID), now.UTC())
	ban, err := scanBanRow(row)
	if err != nil {
		return PlayerBan{}, false
	}
	return ban, true
}

func (p *Postgres) ListDownstreamServers(ctx context.Context) []DownstreamServer {
	rows, err := p.pool.Query(ctx, `
		SELECT id, slug, display_name, status, registration_open, portal_theme, portal_config, extension_providers, created_at, updated_at
		FROM downstream_servers
		ORDER BY display_name ASC
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	servers := make([]DownstreamServer, 0)
	for rows.Next() {
		server, err := scanDownstreamServerRow(rows)
		if err == nil {
			servers = append(servers, server)
		}
	}
	return servers
}

func (p *Postgres) GetDownstreamServer(ctx context.Context, idOrSlug string) (DownstreamServer, error) {
	server, err := scanDownstreamServerRow(p.pool.QueryRow(ctx, `
		SELECT id, slug, display_name, status, registration_open, portal_theme, portal_config, extension_providers, created_at, updated_at
		FROM downstream_servers
		WHERE id = $1 OR slug = $1
	`, idOrSlug))
	if errors.Is(err, pgx.ErrNoRows) {
		return DownstreamServer{}, fmt.Errorf("downstream server not found: %w", ErrNotFound)
	}
	return server, err
}

func (p *Postgres) UpsertDownstreamServer(ctx context.Context, server DownstreamServer) (DownstreamServer, error) {
	server = normalizeDownstreamServer(server)
	if server.ID == "" {
		id, err := identity.RandomProfileUUID()
		if err != nil {
			return DownstreamServer{}, err
		}
		server.ID = id.String()
		server.Slug = server.ID
	}
	theme, err := json.Marshal(server.PortalTheme)
	if err != nil {
		return DownstreamServer{}, err
	}
	config, err := json.Marshal(server.PortalConfig)
	if err != nil {
		return DownstreamServer{}, err
	}
	out, err := scanDownstreamServerRow(p.pool.QueryRow(ctx, `
		INSERT INTO downstream_servers (id, slug, display_name, status, registration_open, portal_theme, portal_config, extension_providers)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO UPDATE
		SET slug = EXCLUDED.slug,
			display_name = EXCLUDED.display_name,
			status = EXCLUDED.status,
			registration_open = EXCLUDED.registration_open,
			portal_theme = EXCLUDED.portal_theme,
			portal_config = EXCLUDED.portal_config,
			extension_providers = EXCLUDED.extension_providers,
			updated_at = now()
		RETURNING id, slug, display_name, status, registration_open, portal_theme, portal_config, extension_providers, created_at, updated_at
	`, server.ID, server.Slug, server.DisplayName, server.Status, server.RegistrationOpen, theme, config, server.ExtensionProviders))
	if err != nil {
		return DownstreamServer{}, err
	}
	return out, nil
}

func (p *Postgres) DeleteDownstreamServer(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM downstream_servers WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("downstream server not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) GetDownstreamServerStatus(ctx context.Context, serverID string) (DownstreamServerStatus, bool) {
	status, err := scanDownstreamServerStatusRow(p.pool.QueryRow(ctx, `
		SELECT server_id, node_id, online_players, max_players, source, reported_at, updated_at
		FROM downstream_server_status
		WHERE server_id = $1
	`, strings.TrimSpace(serverID)))
	if err != nil {
		return DownstreamServerStatus{}, false
	}
	return status, true
}

func (p *Postgres) UpsertDownstreamServerStatus(ctx context.Context, status DownstreamServerStatus) (DownstreamServerStatus, error) {
	status.ServerID = strings.TrimSpace(status.ServerID)
	status.NodeID = strings.TrimSpace(status.NodeID)
	status.Source = strings.TrimSpace(status.Source)
	if status.ServerID == "" {
		return DownstreamServerStatus{}, fmt.Errorf("downstream server status server id is required")
	}
	if status.Source == "" {
		status.Source = "heartbeat"
	}
	if status.OnlinePlayers < 0 {
		status.OnlinePlayers = 0
	}
	if status.MaxPlayers < 0 {
		status.MaxPlayers = 0
	}
	if status.ReportedAt.IsZero() {
		status.ReportedAt = time.Now().UTC()
	}
	return scanDownstreamServerStatusRow(p.pool.QueryRow(ctx, `
		INSERT INTO downstream_server_status (server_id, node_id, online_players, max_players, source, reported_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (server_id) DO UPDATE
		SET node_id = EXCLUDED.node_id,
			online_players = EXCLUDED.online_players,
			max_players = EXCLUDED.max_players,
			source = EXCLUDED.source,
			reported_at = EXCLUDED.reported_at,
			updated_at = now()
		RETURNING server_id, node_id, online_players, max_players, source, reported_at, updated_at
	`, status.ServerID, status.NodeID, status.OnlinePlayers, status.MaxPlayers, status.Source, status.ReportedAt.UTC()))
}

func (p *Postgres) ListDownstreamServerPrivilegedPassports(ctx context.Context, serverID string, query IdentityListQuery) ([]DownstreamServerPrivilegedPassport, int, error) {
	query = normalizeIdentityListQuery(query)
	where := []string{"a.server_id = $1"}
	args := []any{strings.TrimSpace(serverID)}
	next := func(value any) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args))
	}
	if query.Kind != "" {
		where = append(where, "p.kind = "+next(query.Kind))
	}
	if query.Status != "" {
		where = append(where, "p.status = "+next(query.Status))
	}
	if query.Search != "" {
		needle := "%" + query.Search + "%"
		where = append(where, "(p.uuid ILIKE "+next(needle)+" OR replace(p.uuid, '-', '') ILIKE "+next(needle)+" OR p.username ILIKE "+next(needle)+" OR p.username_normalized ILIKE "+next(needle)+" OR coalesce(p.raw_offline_name, '') ILIKE "+next(needle)+")")
	}
	whereSQL := " WHERE " + strings.Join(where, " AND ")
	var total int
	if err := p.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM downstream_server_privileged_passports a
		JOIN passports p ON p.uuid = a.passport_id
	`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, query.PageSize, (query.Page-1)*query.PageSize)
	rows, err := p.pool.Query(ctx, `
		SELECT a.server_id, a.passport_id, a.privileges, a.created_by, a.created_at,
			p.uuid, p.kind, p.uuid, p.username, p.username_normalized, p.raw_offline_name, p.status, p.skin_source,
			p.registration_server_id, p.last_seen_server_id, p.last_seen_at, p.last_seen_ip, p.last_seen_geo, p.created_at, p.updated_at
		FROM downstream_server_privileged_passports a
		JOIN passports p ON p.uuid = a.passport_id
	`+whereSQL+`
		ORDER BY `+downstreamPrivilegeOrderBy(query.Sort, query.Dir)+`
		LIMIT $`+strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []DownstreamServerPrivilegedPassport{}
	for rows.Next() {
		allow, err := scanDownstreamServerPrivilegedPassportRow(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, allow)
	}
	return out, total, rows.Err()
}

func (p *Postgres) AddDownstreamServerPrivilegedPassport(ctx context.Context, serverID string, passportID string, createdBy string) (DownstreamServerPrivilegedPassport, error) {
	passport, err := p.GetPassportByID(ctx, passportID)
	if err != nil {
		return DownstreamServerPrivilegedPassport{}, err
	}
	if passport.Status == identity.PassportStatusDeleted {
		return DownstreamServerPrivilegedPassport{}, fmt.Errorf("passport is deleted")
	}
	var allow DownstreamServerPrivilegedPassport
	err = p.pool.QueryRow(ctx, `
		INSERT INTO downstream_server_privileged_passports (server_id, passport_id, privileges, created_by)
		VALUES ($1, $2, ARRAY['maintenance_join']::text[], $3)
		ON CONFLICT (server_id, passport_id) DO UPDATE
		SET created_by = downstream_server_privileged_passports.created_by
		RETURNING server_id, passport_id, privileges, created_by, created_at
	`, strings.TrimSpace(serverID), strings.TrimSpace(passportID), strings.TrimSpace(createdBy)).Scan(&allow.ServerID, &allow.PassportID, &allow.Privileges, &allow.CreatedBy, &allow.CreatedAt)
	if err != nil {
		return DownstreamServerPrivilegedPassport{}, err
	}
	allow.Passport = passport
	return allow, nil
}

func (p *Postgres) RemoveDownstreamServerPrivilegedPassport(ctx context.Context, serverID string, passportID string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM downstream_server_privileged_passports WHERE server_id = $1 AND passport_id = $2`, strings.TrimSpace(serverID), strings.TrimSpace(passportID))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("downstream server passport allow not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) DownstreamServerHasPrivilegedPassport(ctx context.Context, serverID string, passportID string) bool {
	var exists bool
	err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM downstream_server_privileged_passports WHERE server_id = $1 AND passport_id = $2)`, strings.TrimSpace(serverID), strings.TrimSpace(passportID)).Scan(&exists)
	return err == nil && exists
}

func (p *Postgres) ListLimboBlueprints(ctx context.Context) []LimboBlueprint {
	rows, err := p.pool.Query(ctx, fmt.Sprintf("SELECT %s FROM limbo_blueprints ORDER BY updated_at DESC, name ASC", limboBlueprintSelectColumns))
	if err != nil {
		return nil
	}
	defer rows.Close()
	blueprints := make([]LimboBlueprint, 0)
	for rows.Next() {
		blueprint, err := scanLimboBlueprintRow(rows)
		if err == nil {
			blueprints = append(blueprints, blueprint)
		}
	}
	return blueprints
}

func (p *Postgres) GetLimboBlueprint(ctx context.Context, id string) (LimboBlueprint, error) {
	blueprint, err := scanLimboBlueprintRow(p.pool.QueryRow(ctx, fmt.Sprintf("SELECT %s FROM limbo_blueprints WHERE id = $1", limboBlueprintSelectColumns), id))
	if errors.Is(err, pgx.ErrNoRows) {
		return LimboBlueprint{}, fmt.Errorf("limbo blueprint not found: %w", ErrNotFound)
	}
	return blueprint, err
}

func (p *Postgres) UpsertLimboBlueprint(ctx context.Context, blueprint LimboBlueprint) (LimboBlueprint, error) {
	if strings.TrimSpace(blueprint.ID) == "" {
		id, err := randomID("limbo-blueprint")
		if err != nil {
			return LimboBlueprint{}, err
		}
		blueprint.ID = id
	}
	if blueprint.Preview == nil {
		blueprint.Preview = map[string]any{}
	}
	if blueprint.Config == nil {
		blueprint.Config = map[string]any{}
	}
	preview, err := json.Marshal(blueprint.Preview)
	if err != nil {
		return LimboBlueprint{}, err
	}
	config, err := json.Marshal(blueprint.Config)
	if err != nil {
		return LimboBlueprint{}, err
	}
	out, err := scanLimboBlueprintRow(p.pool.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO limbo_blueprints (id, name, description, filename, content_type, size_bytes, sha256, schematic, preview, config, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10::jsonb, now())
		ON CONFLICT (id) DO UPDATE
		SET name = EXCLUDED.name,
			description = EXCLUDED.description,
			filename = EXCLUDED.filename,
			content_type = EXCLUDED.content_type,
			size_bytes = EXCLUDED.size_bytes,
			sha256 = EXCLUDED.sha256,
			schematic = EXCLUDED.schematic,
			preview = EXCLUDED.preview,
			config = EXCLUDED.config,
			updated_at = now()
		RETURNING %s
	`, limboBlueprintSelectColumns),
		blueprint.ID,
		strings.TrimSpace(blueprint.Name),
		strings.TrimSpace(blueprint.Description),
		strings.TrimSpace(blueprint.Filename),
		strings.TrimSpace(blueprint.ContentType),
		blueprint.SizeBytes,
		strings.TrimSpace(blueprint.SHA256),
		blueprint.Schematic,
		preview,
		config,
	))
	if err != nil {
		return LimboBlueprint{}, err
	}
	return out, nil
}

func (p *Postgres) DeleteLimboBlueprint(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx, "DELETE FROM limbo_blueprints WHERE id = $1", id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("limbo blueprint not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) GetLimboProtocolBundle(ctx context.Context, nodeID string) (LimboProtocolBundle, error) {
	bundle, err := scanLimboProtocolBundleRow(p.pool.QueryRow(ctx, `SELECT `+limboProtocolBundleSelectColumns+` FROM limbo_protocol_bundles WHERE node_id = $1`, strings.TrimSpace(nodeID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return LimboProtocolBundle{}, fmt.Errorf("limbo protocol bundle not found: %w", ErrNotFound)
	}
	return bundle, err
}

func (p *Postgres) UpsertLimboProtocolBundle(ctx context.Context, bundle LimboProtocolBundle) (LimboProtocolBundle, error) {
	bundle.NodeID = strings.TrimSpace(bundle.NodeID)
	if bundle.NodeID == "" {
		return LimboProtocolBundle{}, fmt.Errorf("limbo protocol bundle node id is required")
	}
	return scanLimboProtocolBundleRow(p.pool.QueryRow(ctx, `
		INSERT INTO limbo_protocol_bundles (
			node_id, name, version, filename, content_type, size_bytes, sha256,
			protocols, minecraft_versions, archive, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now())
		ON CONFLICT (node_id) DO UPDATE
		SET name = EXCLUDED.name,
			version = EXCLUDED.version,
			filename = EXCLUDED.filename,
			content_type = EXCLUDED.content_type,
			size_bytes = EXCLUDED.size_bytes,
			sha256 = EXCLUDED.sha256,
			protocols = EXCLUDED.protocols,
			minecraft_versions = EXCLUDED.minecraft_versions,
			archive = EXCLUDED.archive,
			updated_at = now()
		RETURNING `+limboProtocolBundleSelectColumns,
		bundle.NodeID,
		strings.TrimSpace(bundle.Name),
		strings.TrimSpace(bundle.Version),
		strings.TrimSpace(bundle.Filename),
		strings.TrimSpace(bundle.ContentType),
		bundle.SizeBytes,
		strings.TrimSpace(bundle.SHA256),
		bundle.Protocols,
		bundle.MinecraftVersions,
		bundle.Archive,
	))
}

func (p *Postgres) DeleteLimboProtocolBundle(ctx context.Context, nodeID string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM limbo_protocol_bundles WHERE node_id = $1`, strings.TrimSpace(nodeID))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("limbo protocol bundle not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) GetLimboProtocolStatus(ctx context.Context, nodeID string) (LimboProtocolStatus, error) {
	status, err := scanLimboProtocolStatusRow(p.pool.QueryRow(ctx, `SELECT `+limboProtocolStatusSelectColumns+` FROM limbo_protocol_status WHERE node_id = $1`, strings.TrimSpace(nodeID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return LimboProtocolStatus{}, fmt.Errorf("limbo protocol status not found: %w", ErrNotFound)
	}
	return status, err
}

func (p *Postgres) UpsertLimboProtocolStatus(ctx context.Context, status LimboProtocolStatus) (LimboProtocolStatus, error) {
	status.NodeID = strings.TrimSpace(status.NodeID)
	if status.NodeID == "" {
		return LimboProtocolStatus{}, fmt.Errorf("limbo protocol status node id is required")
	}
	if status.ReportedAt.IsZero() {
		status.ReportedAt = time.Now().UTC()
	}
	return scanLimboProtocolStatusRow(p.pool.QueryRow(ctx, `
		INSERT INTO limbo_protocol_status (
			node_id, name, version, sha256, protocols, minecraft_versions, last_error, reported_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now())
		ON CONFLICT (node_id) DO UPDATE
		SET name = EXCLUDED.name,
			version = EXCLUDED.version,
			sha256 = EXCLUDED.sha256,
			protocols = EXCLUDED.protocols,
			minecraft_versions = EXCLUDED.minecraft_versions,
			last_error = EXCLUDED.last_error,
			reported_at = EXCLUDED.reported_at,
			updated_at = now()
		RETURNING `+limboProtocolStatusSelectColumns,
		status.NodeID,
		strings.TrimSpace(status.Name),
		strings.TrimSpace(status.Version),
		strings.TrimSpace(status.SHA256),
		status.Protocols,
		status.MinecraftVersions,
		strings.TrimSpace(status.LastError),
		status.ReportedAt.UTC(),
	))
}

func (p *Postgres) ListVelocityRuntimeReleases(ctx context.Context) []VelocityRuntimeRelease {
	rows, err := p.pool.Query(ctx, `SELECT `+velocityRuntimeReleaseSelectColumns+` FROM velocity_runtime_releases ORDER BY created_at DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]VelocityRuntimeRelease, 0)
	for rows.Next() {
		release, scanErr := scanVelocityRuntimeReleaseRow(rows)
		if scanErr == nil {
			out = append(out, release)
		}
	}
	return out
}

func (p *Postgres) GetVelocityRuntimeRelease(ctx context.Context, id string) (VelocityRuntimeRelease, error) {
	release, err := scanVelocityRuntimeReleaseRow(p.pool.QueryRow(ctx, `SELECT `+velocityRuntimeReleaseSelectColumns+` FROM velocity_runtime_releases WHERE id = $1`, strings.TrimSpace(id)))
	if errors.Is(err, pgx.ErrNoRows) {
		return VelocityRuntimeRelease{}, fmt.Errorf("velocity runtime release not found: %w", ErrNotFound)
	}
	return release, err
}

func (p *Postgres) UpsertVelocityRuntimeRelease(ctx context.Context, release VelocityRuntimeRelease) (VelocityRuntimeRelease, error) {
	release.ID = strings.TrimSpace(release.ID)
	if release.ID == "" {
		return VelocityRuntimeRelease{}, fmt.Errorf("velocity runtime release id is required")
	}
	return scanVelocityRuntimeReleaseRow(p.pool.QueryRow(ctx, `
		INSERT INTO velocity_runtime_releases (
			id, version, api_version, entrypoint, filename, content_type, size_bytes, sha256, artifact, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
		ON CONFLICT (id) DO UPDATE
		SET version = EXCLUDED.version,
			api_version = EXCLUDED.api_version,
			entrypoint = EXCLUDED.entrypoint,
			filename = EXCLUDED.filename,
			content_type = EXCLUDED.content_type,
			size_bytes = EXCLUDED.size_bytes,
			sha256 = EXCLUDED.sha256,
			artifact = EXCLUDED.artifact,
			updated_at = now()
		RETURNING `+velocityRuntimeReleaseSelectColumns,
		release.ID,
		strings.TrimSpace(release.Version),
		release.APIVersion,
		strings.TrimSpace(release.Entrypoint),
		strings.TrimSpace(release.Filename),
		strings.TrimSpace(release.ContentType),
		release.SizeBytes,
		strings.TrimSpace(release.SHA256),
		release.Artifact,
	))
}

func (p *Postgres) DeleteVelocityRuntimeRelease(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM velocity_runtime_releases WHERE id = $1`, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("velocity runtime release not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) GetVelocityRuntimeStatus(ctx context.Context, nodeID string) (VelocityRuntimeStatus, error) {
	status, err := scanVelocityRuntimeStatusRow(p.pool.QueryRow(ctx, `SELECT `+velocityRuntimeStatusSelectColumns+` FROM velocity_runtime_status WHERE node_id = $1`, strings.TrimSpace(nodeID)))
	if errors.Is(err, pgx.ErrNoRows) {
		return VelocityRuntimeStatus{}, fmt.Errorf("velocity runtime status not found: %w", ErrNotFound)
	}
	return status, err
}

func (p *Postgres) UpsertVelocityRuntimeStatus(ctx context.Context, status VelocityRuntimeStatus) (VelocityRuntimeStatus, error) {
	status.NodeID = strings.TrimSpace(status.NodeID)
	if status.NodeID == "" {
		return VelocityRuntimeStatus{}, fmt.Errorf("velocity runtime status node id is required")
	}
	if status.ReportedAt.IsZero() {
		status.ReportedAt = time.Now().UTC()
	}
	return scanVelocityRuntimeStatusRow(p.pool.QueryRow(ctx, `
		INSERT INTO velocity_runtime_status (
			node_id, state, api_version, version, sha256, target_version, target_sha256, last_error, reported_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
		ON CONFLICT (node_id) DO UPDATE
		SET state = EXCLUDED.state,
			api_version = EXCLUDED.api_version,
			version = EXCLUDED.version,
			sha256 = EXCLUDED.sha256,
			target_version = EXCLUDED.target_version,
			target_sha256 = EXCLUDED.target_sha256,
			last_error = EXCLUDED.last_error,
			reported_at = EXCLUDED.reported_at,
			updated_at = now()
		RETURNING `+velocityRuntimeStatusSelectColumns,
		status.NodeID,
		strings.TrimSpace(status.State),
		status.APIVersion,
		strings.TrimSpace(status.Version),
		strings.TrimSpace(status.SHA256),
		strings.TrimSpace(status.TargetVersion),
		strings.TrimSpace(status.TargetSHA256),
		strings.TrimSpace(status.LastError),
		status.ReportedAt.UTC(),
	))
}

func (p *Postgres) SaveTransferGrant(ctx context.Context, grant auth.TransferGrant) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO transfer_grants (
			id,
			player_id,
			passport_id,
			server_id,
			portal_node_id,
			portal_source,
			remote_ip,
			gate_node_id,
			token_hash,
			uuid,
			protocol_name,
			target_host,
			target_port,
			created_at,
			expires_at,
			consumed_at
		)
		VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
	`, grant.ID, grant.PlayerID, grant.PassportID, grant.ServerID, grant.PortalNodeID, grant.PortalSource, grant.RemoteIP, grant.GateNodeID, grant.TokenHash, grant.UUID, grant.ProtocolName, grant.TargetHost, grant.TargetPort, grant.CreatedAt, grant.ExpiresAt, grant.ConsumedAt)
	return err
}

func (p *Postgres) GetPendingTransferGrantByProtocolName(ctx context.Context, serverID string, protocolName string, now time.Time) (auth.TransferGrant, error) {
	grant, err := scanTransferGrantRow(p.pool.QueryRow(ctx, `
		SELECT id, player_id, COALESCE(passport_id, ''), server_id, portal_node_id, portal_source, remote_ip, gate_node_id, token_hash, uuid, protocol_name, target_host, target_port, created_at, expires_at, consumed_at
		FROM transfer_grants
		WHERE server_id = $1
			AND lower(protocol_name) = lower($2)
			AND consumed_at IS NULL
			AND expires_at > $3
		ORDER BY created_at DESC
		LIMIT 1
	`, strings.TrimSpace(serverID), strings.TrimSpace(protocolName), now.UTC()))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.TransferGrant{}, fmt.Errorf("transfer grant not found: %w", ErrNotFound)
	}
	return grant, err
}

func (p *Postgres) ConsumeTransferGrant(ctx context.Context, tokenHash string, serverID string, uuid string, protocolName string, gateNodeID string, allowedPortalSources []string, now time.Time) (auth.TransferGrant, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return auth.TransferGrant{}, err
	}
	defer tx.Rollback(ctx)

	grant, err := scanTransferGrantRow(tx.QueryRow(ctx, `
		SELECT id, player_id, COALESCE(passport_id, ''), server_id, portal_node_id, portal_source, remote_ip, gate_node_id, token_hash, uuid, protocol_name, target_host, target_port, created_at, expires_at, consumed_at
		FROM transfer_grants
		WHERE token_hash = $1
		FOR UPDATE
	`, tokenHash))
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.TransferGrant{}, fmt.Errorf("transfer grant not found: %w", ErrNotFound)
	}
	if err != nil {
		return auth.TransferGrant{}, err
	}
	if grant.ConsumedAt != nil {
		return auth.TransferGrant{}, fmt.Errorf("transfer grant already consumed")
	}
	if !now.UTC().Before(grant.ExpiresAt) {
		return auth.TransferGrant{}, fmt.Errorf("transfer grant expired")
	}
	if grant.ServerID != serverID {
		return auth.TransferGrant{}, fmt.Errorf("transfer grant target mismatch")
	}
	if grant.UUID != uuid {
		return auth.TransferGrant{}, fmt.Errorf("transfer grant uuid mismatch")
	}
	if !strings.EqualFold(grant.ProtocolName, protocolName) {
		return auth.TransferGrant{}, fmt.Errorf("transfer grant protocol name mismatch")
	}
	if !portalGrantSourceAllowed(grant, allowedPortalSources) {
		return auth.TransferGrant{}, fmt.Errorf("transfer grant portal source denied")
	}
	consumedAt := now.UTC()
	grant.GateNodeID = gateNodeID
	grant.ConsumedAt = &consumedAt
	err = scanTransferGrantRowInto(tx.QueryRow(ctx, `
		UPDATE transfer_grants
		SET consumed_at = $2,
			gate_node_id = $3
		WHERE token_hash = $1
		RETURNING id, player_id, COALESCE(passport_id, ''), server_id, portal_node_id, portal_source, remote_ip, gate_node_id, token_hash, uuid, protocol_name, target_host, target_port, created_at, expires_at, consumed_at
	`, tokenHash, consumedAt, gateNodeID), &grant)
	if err != nil {
		return auth.TransferGrant{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return auth.TransferGrant{}, err
	}
	return grant, nil
}

func (p *Postgres) ListExtensionPlayerData(ctx context.Context, playerID string, serverSlug string, includePrivate bool) []ExtensionPlayerData {
	query := `
		SELECT id, server_id, player_id, provider, schema_json, data_json, visibility, source, created_at, updated_at
		FROM extension_player_data
		WHERE player_id = $1
		  AND ($2 = '' OR server_id = $2)
		  AND ($3 OR visibility <> 'private')
		ORDER BY server_id ASC, provider ASC
	`
	rows, err := p.pool.Query(ctx, query, playerID, serverSlug, includePrivate)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make([]ExtensionPlayerData, 0)
	for rows.Next() {
		data, err := scanExtensionPlayerDataRow(rows)
		if err == nil {
			out = append(out, data)
		}
	}
	return out
}

func (p *Postgres) UpsertExtensionPlayerData(ctx context.Context, data ExtensionPlayerData) (ExtensionPlayerData, error) {
	if data.ID == "" {
		id, err := randomID("extdata")
		if err != nil {
			return ExtensionPlayerData{}, err
		}
		data.ID = id
	}
	if data.Visibility == "" {
		data.Visibility = extensions.VisibilityPlayerVisible
	}
	if data.Source == "" {
		data.Source = "node_api"
	}
	schema, err := json.Marshal(data.Schema)
	if err != nil {
		return ExtensionPlayerData{}, err
	}
	values, err := json.Marshal(data.Values)
	if err != nil {
		return ExtensionPlayerData{}, err
	}
	out, err := scanExtensionPlayerDataRow(p.pool.QueryRow(ctx, `
		INSERT INTO extension_player_data (id, server_id, player_id, provider, schema_json, data_json, visibility, source)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (server_id, player_id, provider) DO UPDATE
		SET schema_json = EXCLUDED.schema_json,
			data_json = EXCLUDED.data_json,
			visibility = EXCLUDED.visibility,
			source = EXCLUDED.source,
			updated_at = now()
		RETURNING id, server_id, player_id, provider, schema_json, data_json, visibility, source, created_at, updated_at
	`, data.ID, data.ServerID, data.PlayerID, data.Provider, schema, values, data.Visibility, data.Source))
	if err != nil {
		return ExtensionPlayerData{}, err
	}
	return out, nil
}

func (p *Postgres) ListAdminRoles(ctx context.Context) []rbac.Role {
	rows, err := p.pool.Query(ctx, `
		SELECT id, name, description, permissions, system, created_at, updated_at
		FROM admin_roles
		ORDER BY id ASC
	`)
	if err != nil {
		return rbac.DefaultRoles()
	}
	defer rows.Close()
	roles := make([]rbac.Role, 0)
	for rows.Next() {
		var role rbac.Role
		if err := rows.Scan(&role.ID, &role.Name, &role.Description, &role.Permissions, &role.System, &role.CreatedAt, &role.UpdatedAt); err == nil {
			role.Permissions = rbac.NormalizePermissions(role.Permissions)
			roles = append(roles, role)
		}
	}
	return rbac.MergeDefaultRoles(roles)
}

func (p *Postgres) ListAdminUsers(ctx context.Context) []AdminUser {
	rows, err := p.pool.Query(ctx, `
		SELECT id, username, coalesce(email, ''), password_hash, role_id, status, created_at, updated_at
		FROM admin_users
		ORDER BY username ASC
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	users := make([]AdminUser, 0)
	for rows.Next() {
		user, err := scanAdminUserRow(rows)
		if err == nil {
			user.PasswordHash = ""
			users = append(users, user)
		}
	}
	return users
}

func (p *Postgres) GetAdminUser(ctx context.Context, id string) (AdminUser, error) {
	user, err := scanAdminUserRow(p.pool.QueryRow(ctx, `
		SELECT id, username, coalesce(email, ''), password_hash, role_id, status, created_at, updated_at
		FROM admin_users
		WHERE id = $1
	`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminUser{}, fmt.Errorf("admin user not found: %w", ErrNotFound)
	}
	return user, err
}

func (p *Postgres) FindAdminUserByIdentifier(ctx context.Context, identifier string) (AdminUser, error) {
	user, err := scanAdminUserRow(p.pool.QueryRow(ctx, `
		SELECT id, username, coalesce(email, ''), password_hash, role_id, status, created_at, updated_at
		FROM admin_users
		WHERE lower(username) = lower($1) OR lower(coalesce(email, '')) = lower($1)
	`, strings.TrimSpace(identifier)))
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminUser{}, fmt.Errorf("admin user not found: %w", ErrNotFound)
	}
	return user, err
}

func (p *Postgres) CreateAdminUser(ctx context.Context, user AdminUser) (AdminUser, error) {
	id, err := randomID("admin")
	if err != nil {
		return AdminUser{}, err
	}
	user.ID = id
	if user.Status == "" {
		user.Status = "active"
	}
	email := any(nil)
	if user.Email != "" {
		email = user.Email
	}
	err = p.pool.QueryRow(ctx, `
		INSERT INTO admin_users (id, username, email, password_hash, role_id, status)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id, username, coalesce(email, ''), password_hash, role_id, status, created_at, updated_at
	`, user.ID, user.Username, email, user.PasswordHash, user.Role, user.Status).Scan(
		&user.ID,
		&user.Username,
		&user.Email,
		&user.PasswordHash,
		&user.Role,
		&user.Status,
		&user.CreatedAt,
		&user.UpdatedAt,
	)
	if err != nil {
		return AdminUser{}, err
	}
	user.PasswordHash = ""
	return user, nil
}

func (p *Postgres) UpdateAdminUserProfile(ctx context.Context, id string, username string, email string) (AdminUser, error) {
	emailValue := any(nil)
	if email != "" {
		emailValue = email
	}
	user, err := scanAdminUserRow(p.pool.QueryRow(ctx, `
		UPDATE admin_users
		SET username = $2, email = $3, updated_at = now()
		WHERE id = $1
		RETURNING id, username, coalesce(email, ''), password_hash, role_id, status, created_at, updated_at
	`, id, username, emailValue))
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminUser{}, fmt.Errorf("admin user not found: %w", ErrNotFound)
	}
	if err != nil {
		return AdminUser{}, err
	}
	user.PasswordHash = ""
	return user, nil
}

func (p *Postgres) UpdateAdminUser(ctx context.Context, user AdminUser) (AdminUser, error) {
	emailValue := any(nil)
	if user.Email != "" {
		emailValue = user.Email
	}
	updated, err := scanAdminUserRow(p.pool.QueryRow(ctx, `
		UPDATE admin_users
		SET username = $2, email = $3, role_id = $4, status = $5, updated_at = now()
		WHERE id = $1
		RETURNING id, username, coalesce(email, ''), password_hash, role_id, status, created_at, updated_at
	`, user.ID, user.Username, emailValue, user.Role, user.Status))
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminUser{}, fmt.Errorf("admin user not found: %w", ErrNotFound)
	}
	if err != nil {
		return AdminUser{}, err
	}
	updated.PasswordHash = ""
	return updated, nil
}

func (p *Postgres) UpdateAdminUserPassword(ctx context.Context, id string, passwordHash string) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE admin_users
		SET password_hash = $2, updated_at = now()
		WHERE id = $1
	`, id, passwordHash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("admin user not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) GetAdminProfile(ctx context.Context, adminID string) (AdminProfile, error) {
	var profile AdminProfile
	err := p.pool.QueryRow(ctx, `
		SELECT admin_id, username, coalesce(email, ''), coalesce(avatar_url, ''), created_at, updated_at
		FROM admin_profiles
		WHERE admin_id = $1
	`, adminID).Scan(
		&profile.AdminID,
		&profile.Username,
		&profile.Email,
		&profile.AvatarURL,
		&profile.CreatedAt,
		&profile.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminProfile{}, fmt.Errorf("admin profile not found: %w", ErrNotFound)
	}
	return profile, err
}

func (p *Postgres) UpsertAdminProfile(ctx context.Context, profile AdminProfile) (AdminProfile, error) {
	emailValue := any(nil)
	if profile.Email != "" {
		emailValue = profile.Email
	}
	err := p.pool.QueryRow(ctx, `
		INSERT INTO admin_profiles (admin_id, username, email, avatar_url)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (admin_id) DO UPDATE SET
			username = EXCLUDED.username,
			email = EXCLUDED.email,
			avatar_url = EXCLUDED.avatar_url,
			updated_at = now()
		RETURNING admin_id, username, coalesce(email, ''), coalesce(avatar_url, ''), created_at, updated_at
	`, profile.AdminID, profile.Username, emailValue, profile.AvatarURL).Scan(
		&profile.AdminID,
		&profile.Username,
		&profile.Email,
		&profile.AvatarURL,
		&profile.CreatedAt,
		&profile.UpdatedAt,
	)
	return profile, err
}

func (p *Postgres) UpsertAdminRole(ctx context.Context, role rbac.Role) (rbac.Role, error) {
	if base, ok := rbac.DefaultRole(role.ID); ok {
		if base.System {
			return rbac.Role{}, fmt.Errorf("system role cannot be modified")
		}
		if role.Name == "" {
			role.Name = base.Name
		}
		if role.Description == "" {
			role.Description = base.Description
		}
	}
	role.Permissions = rbac.NormalizePermissions(role.Permissions)
	if role.ID == "" {
		return rbac.Role{}, fmt.Errorf("role id is required")
	}
	err := p.pool.QueryRow(ctx, `
		INSERT INTO admin_roles (id, name, description, permissions, system)
		VALUES ($1, $2, $3, $4, false)
		ON CONFLICT (id) DO UPDATE SET
			name = EXCLUDED.name,
			description = EXCLUDED.description,
			permissions = EXCLUDED.permissions,
			updated_at = now()
		RETURNING id, name, description, permissions, system, created_at, updated_at
	`, role.ID, role.Name, role.Description, role.Permissions).Scan(
		&role.ID,
		&role.Name,
		&role.Description,
		&role.Permissions,
		&role.System,
		&role.CreatedAt,
		&role.UpdatedAt,
	)
	if err != nil {
		return rbac.Role{}, err
	}
	role.Permissions = rbac.NormalizePermissions(role.Permissions)
	return role, nil
}

func (p *Postgres) DeleteAdminRole(ctx context.Context, id string) error {
	id = rbac.RoleID(id)
	if base, ok := rbac.DefaultRole(id); ok && base.System {
		return fmt.Errorf("system role cannot be deleted")
	}
	var assigned bool
	if err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM admin_users WHERE role_id = $1)`, id).Scan(&assigned); err != nil {
		return err
	}
	if assigned {
		return fmt.Errorf("role is still assigned")
	}
	tag, err := p.pool.Exec(ctx, `DELETE FROM admin_roles WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("role not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) GetAdminSecurity(ctx context.Context, adminID string) (AdminSecurity, error) {
	var security AdminSecurity
	err := p.pool.QueryRow(ctx, `
		SELECT admin_id, totp_enabled, coalesce(totp_secret, ''), mfa_requirement, preferred_locale, preferred_theme, created_at, updated_at
		FROM admin_security
		WHERE admin_id = $1
	`, adminID).Scan(
		&security.AdminID,
		&security.TOTPEnabled,
		&security.TOTPSecret,
		&security.MFARequirement,
		&security.PreferredLocale,
		&security.PreferredTheme,
		&security.CreatedAt,
		&security.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return defaultAdminSecurity(adminID), nil
	}
	return security, err
}

func (p *Postgres) UpsertAdminSecurity(ctx context.Context, security AdminSecurity) (AdminSecurity, error) {
	if security.MFARequirement == "" {
		security.MFARequirement = "new_device"
	}
	if security.PreferredLocale == "" {
		security.PreferredLocale = "system"
	}
	if security.PreferredTheme == "" {
		security.PreferredTheme = "system"
	}
	err := p.pool.QueryRow(ctx, `
		INSERT INTO admin_security (admin_id, totp_enabled, totp_secret, mfa_requirement, preferred_locale, preferred_theme)
		VALUES ($1, $2, nullif($3, ''), $4, $5, $6)
		ON CONFLICT (admin_id) DO UPDATE SET
			totp_enabled = EXCLUDED.totp_enabled,
			totp_secret = EXCLUDED.totp_secret,
			mfa_requirement = EXCLUDED.mfa_requirement,
			preferred_locale = EXCLUDED.preferred_locale,
			preferred_theme = EXCLUDED.preferred_theme,
			updated_at = now()
		RETURNING admin_id, totp_enabled, coalesce(totp_secret, ''), mfa_requirement, preferred_locale, preferred_theme, created_at, updated_at
	`, security.AdminID, security.TOTPEnabled, security.TOTPSecret, security.MFARequirement, security.PreferredLocale, security.PreferredTheme).Scan(
		&security.AdminID,
		&security.TOTPEnabled,
		&security.TOTPSecret,
		&security.MFARequirement,
		&security.PreferredLocale,
		&security.PreferredTheme,
		&security.CreatedAt,
		&security.UpdatedAt,
	)
	return security, err
}

func (p *Postgres) ListAdminPasskeys(ctx context.Context, adminID string) []AdminPasskey {
	rows, err := p.pool.Query(ctx, `
		SELECT id, admin_id, name, credential_json, created_at, last_used_at
		FROM admin_passkeys
		WHERE admin_id = $1
		ORDER BY created_at ASC
	`, adminID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	passkeys := make([]AdminPasskey, 0)
	for rows.Next() {
		passkey, err := scanAdminPasskeyRow(rows)
		if err == nil {
			passkeys = append(passkeys, passkey)
		}
	}
	return passkeys
}

func (p *Postgres) CreateAdminPasskey(ctx context.Context, passkey AdminPasskey) (AdminPasskey, error) {
	id, err := randomID("passkey")
	if err != nil {
		return AdminPasskey{}, err
	}
	passkey.ID = id
	credentialJSON, err := json.Marshal(passkey.Credential)
	if err != nil {
		return AdminPasskey{}, err
	}
	return scanAdminPasskeyRow(p.pool.QueryRow(ctx, `
		INSERT INTO admin_passkeys (id, admin_id, name, credential_id, credential_json)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, admin_id, name, credential_json, created_at, last_used_at
	`, passkey.ID, passkey.AdminID, passkey.Name, passkey.Credential.ID, credentialJSON))
}

func (p *Postgres) UpdateAdminPasskeyCredential(ctx context.Context, id string, credential webauthn.Credential, lastUsedAt time.Time) error {
	credentialJSON, err := json.Marshal(credential)
	if err != nil {
		return err
	}
	tag, err := p.pool.Exec(ctx, `
		UPDATE admin_passkeys
		SET credential_json = $2, last_used_at = $3
		WHERE id = $1
	`, id, credentialJSON, lastUsedAt.UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("passkey not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) DeleteAdminPasskey(ctx context.Context, adminID string, id string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM admin_passkeys WHERE admin_id = $1 AND id = $2`, adminID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("passkey not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) SavePendingAdminMFA(ctx context.Context, pending PendingAdminMFA) (PendingAdminMFA, error) {
	id, err := randomID("mfa")
	if err != nil {
		return PendingAdminMFA{}, err
	}
	pending.ID = id
	err = p.pool.QueryRow(ctx, `
		INSERT INTO pending_admin_mfa (id, admin_id, webauthn_session_json, expires_at)
		VALUES ($1, $2, $3, $4)
		RETURNING id, admin_id, coalesce(webauthn_session_json, '{}'::jsonb), expires_at
	`, pending.ID, pending.AdminID, optionalJSON(pending.WebAuthnSessionJSON), pending.ExpiresAt).Scan(
		&pending.ID,
		&pending.AdminID,
		&pending.WebAuthnSessionJSON,
		&pending.ExpiresAt,
	)
	return pending, err
}

func (p *Postgres) GetPendingAdminMFA(ctx context.Context, id string) (PendingAdminMFA, error) {
	var pending PendingAdminMFA
	err := p.pool.QueryRow(ctx, `
		SELECT id, admin_id, coalesce(webauthn_session_json, '{}'::jsonb), expires_at
		FROM pending_admin_mfa
		WHERE id = $1
	`, id).Scan(&pending.ID, &pending.AdminID, &pending.WebAuthnSessionJSON, &pending.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return PendingAdminMFA{}, fmt.Errorf("pending mfa not found: %w", ErrNotFound)
	}
	return pending, err
}

func (p *Postgres) DeletePendingAdminMFA(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM pending_admin_mfa WHERE id = $1`, id)
	return err
}

func (p *Postgres) CreateAdminTrustedDevice(ctx context.Context, device AdminTrustedDevice) (AdminTrustedDevice, error) {
	id, err := randomID("trusted")
	if err != nil {
		return AdminTrustedDevice{}, err
	}
	device.ID = id
	err = p.pool.QueryRow(ctx, `
		INSERT INTO admin_trusted_devices (id, admin_id, token_hash, user_agent, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, admin_id, token_hash, user_agent, created_at, expires_at
	`, device.ID, device.AdminID, device.TokenHash, device.UserAgent, device.ExpiresAt).Scan(
		&device.ID,
		&device.AdminID,
		&device.TokenHash,
		&device.UserAgent,
		&device.CreatedAt,
		&device.ExpiresAt,
	)
	return device, err
}

func (p *Postgres) GetAdminTrustedDevice(ctx context.Context, tokenHash string, now time.Time) (AdminTrustedDevice, error) {
	var device AdminTrustedDevice
	err := p.pool.QueryRow(ctx, `
		SELECT id, admin_id, token_hash, user_agent, created_at, expires_at
		FROM admin_trusted_devices
		WHERE token_hash = $1 AND expires_at > $2
	`, tokenHash, now.UTC()).Scan(
		&device.ID,
		&device.AdminID,
		&device.TokenHash,
		&device.UserAgent,
		&device.CreatedAt,
		&device.ExpiresAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminTrustedDevice{}, fmt.Errorf("trusted device not found: %w", ErrNotFound)
	}
	return device, err
}

func (p *Postgres) SaveAdminPasswordReset(ctx context.Context, reset AdminPasswordReset) (AdminPasswordReset, error) {
	id, err := randomID("admin-reset")
	if err != nil {
		return AdminPasswordReset{}, err
	}
	reset.ID = id
	err = p.pool.QueryRow(ctx, `
		INSERT INTO admin_password_resets (id, admin_id, token_hash, expires_at)
		VALUES ($1, $2, $3, $4)
		RETURNING id, admin_id, token_hash, created_at, expires_at, used_at
	`, reset.ID, reset.AdminID, reset.TokenHash, reset.ExpiresAt).Scan(
		&reset.ID,
		&reset.AdminID,
		&reset.TokenHash,
		&reset.CreatedAt,
		&reset.ExpiresAt,
		&reset.UsedAt,
	)
	return reset, err
}

func (p *Postgres) GetAdminPasswordReset(ctx context.Context, tokenHash string, now time.Time) (AdminPasswordReset, error) {
	var reset AdminPasswordReset
	err := p.pool.QueryRow(ctx, `
		SELECT id, admin_id, token_hash, created_at, expires_at, used_at
		FROM admin_password_resets
		WHERE token_hash = $1 AND used_at IS NULL AND expires_at > $2
	`, tokenHash, now.UTC()).Scan(
		&reset.ID,
		&reset.AdminID,
		&reset.TokenHash,
		&reset.CreatedAt,
		&reset.ExpiresAt,
		&reset.UsedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminPasswordReset{}, fmt.Errorf("password reset not found: %w", ErrNotFound)
	}
	return reset, err
}

func (p *Postgres) MarkAdminPasswordResetUsed(ctx context.Context, id string, now time.Time) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE admin_password_resets
		SET used_at = $2
		WHERE id = $1 AND used_at IS NULL
	`, id, now.UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("password reset not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) ListExternalAPITokens(ctx context.Context) []ExternalAPIToken {
	rows, err := p.pool.Query(ctx, `
		SELECT `+externalAPITokenSelectColumns+`
		FROM external_api_tokens
		ORDER BY created_at DESC
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	tokens := make([]ExternalAPIToken, 0)
	for rows.Next() {
		token, err := scanExternalAPITokenRow(rows)
		if err == nil {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

func (p *Postgres) GetExternalAPIToken(ctx context.Context, id string) (ExternalAPIToken, error) {
	token, err := scanExternalAPITokenRow(p.pool.QueryRow(ctx, `
		SELECT `+externalAPITokenSelectColumns+`
		FROM external_api_tokens
		WHERE id = $1
	`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return ExternalAPIToken{}, fmt.Errorf("external api token not found: %w", ErrNotFound)
	}
	return token, err
}

func (p *Postgres) CreateExternalAPIToken(ctx context.Context, token ExternalAPIToken) (ExternalAPIToken, error) {
	id, err := randomID("extapi")
	if err != nil {
		return ExternalAPIToken{}, err
	}
	token.ID = id
	if token.Status == "" {
		token.Status = ExternalAPITokenActive
	}
	created, err := scanExternalAPITokenRow(p.pool.QueryRow(ctx, `
		INSERT INTO external_api_tokens (id, name, token_hash, token_fingerprint, status, created_by)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+externalAPITokenSelectColumns+`
	`, token.ID, token.Name, token.TokenHash, token.TokenFingerprint, string(token.Status), token.CreatedBy))
	return created, err
}

func (p *Postgres) UpdateExternalAPIToken(ctx context.Context, token ExternalAPIToken) (ExternalAPIToken, error) {
	updated, err := scanExternalAPITokenRow(p.pool.QueryRow(ctx, `
		UPDATE external_api_tokens
		SET name = $2, status = $3, updated_at = now()
		WHERE id = $1
		RETURNING `+externalAPITokenSelectColumns+`
	`, token.ID, token.Name, string(token.Status)))
	if errors.Is(err, pgx.ErrNoRows) {
		return ExternalAPIToken{}, fmt.Errorf("external api token not found: %w", ErrNotFound)
	}
	return updated, err
}

func (p *Postgres) DeleteExternalAPIToken(ctx context.Context, id string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM external_api_tokens WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("external api token not found: %w", ErrNotFound)
	}
	return nil
}

func (p *Postgres) AuthenticateExternalAPIToken(ctx context.Context, rawToken string, now time.Time, clientIP string, path string) (ExternalAPIToken, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT `+externalAPITokenSelectColumns+`
		FROM external_api_tokens
		WHERE status = 'active'
	`)
	if err != nil {
		return ExternalAPIToken{}, err
	}
	defer rows.Close()
	for rows.Next() {
		token, err := scanExternalAPITokenRow(rows)
		if err != nil {
			continue
		}
		if !auth.ConstantTimeTokenEqual("external-api", rawToken, token.TokenHash) {
			continue
		}
		updated, err := scanExternalAPITokenRow(p.pool.QueryRow(ctx, `
			UPDATE external_api_tokens
			SET call_count = call_count + 1,
				last_used_at = $2,
				last_used_ip = $3,
				last_used_path = $4,
				updated_at = $2
			WHERE id = $1
			RETURNING `+externalAPITokenSelectColumns+`
		`, token.ID, now.UTC(), strings.TrimSpace(clientIP), strings.TrimSpace(path)))
		if errors.Is(err, pgx.ErrNoRows) {
			return ExternalAPIToken{}, fmt.Errorf("external api token not found: %w", ErrNotFound)
		}
		return updated, err
	}
	return ExternalAPIToken{}, fmt.Errorf("external api token not found: %w", ErrNotFound)
}

type playerScanner interface {
	Scan(dest ...any) error
}

func scanPassportRow(row playerScanner) (identity.Passport, error) {
	var passport identity.Passport
	var uuidText string
	var rawOfflineName *string
	var kind string
	var status string
	var skinSource string
	var registrationServer *string
	var lastSeenServer *string
	var lastSeenAt *time.Time
	var lastSeenIP *string
	var lastSeenGeoRaw []byte
	var attributesRaw []byte
	err := row.Scan(
		&passport.ID,
		&kind,
		&uuidText,
		&passport.Username,
		&passport.UsernameNormalized,
		&rawOfflineName,
		&status,
		&skinSource,
		&registrationServer,
		&lastSeenServer,
		&lastSeenAt,
		&lastSeenIP,
		&lastSeenGeoRaw,
		&attributesRaw,
		&passport.CreatedAt,
		&passport.UpdatedAt,
	)
	if err != nil {
		return identity.Passport{}, err
	}
	uuid, err := identity.ParseUUID(uuidText)
	if err != nil {
		return identity.Passport{}, err
	}
	passport.UUID = uuid
	passport.ID = uuid.String()
	passport.Kind = identity.PassportKind(kind)
	passport.Status = identity.PassportStatus(status)
	passport.SkinSource = NormalizePassportSkinSource(passport.Kind, skinSource)
	if passport.Kind == identity.PassportKindPremium {
		premiumUUID := uuid
		passport.PremiumUUID = &premiumUUID
	}
	if rawOfflineName != nil {
		passport.RawOfflineName = *rawOfflineName
	}
	if registrationServer != nil {
		passport.RegistrationServer = *registrationServer
	}
	if lastSeenServer != nil {
		passport.LastSeenServer = *lastSeenServer
	}
	if lastSeenIP != nil {
		passport.LastSeenIP = *lastSeenIP
	}
	passport.LastSeenGeo = unmarshalIPGeo(lastSeenGeoRaw)
	passport.LastSeenAt = lastSeenAt
	passport.Attributes = unmarshalAttributes(attributesRaw)
	return passport, nil
}

func scanProfileRow(row playerScanner) (identity.Profile, error) {
	var profile identity.Profile
	var uuidText string
	var status string
	var propertiesJSON []byte
	var createdFrom *string
	var lastSeenServer *string
	var lastSeenAt *time.Time
	var lastSeenIP *string
	var lastSeenGeoRaw []byte
	var attributesRaw []byte
	err := row.Scan(
		&profile.ID,
		&uuidText,
		&profile.ProtocolName,
		&profile.NormalizedName,
		&profile.DisplayName,
		&status,
		&profile.SkinSource,
		&propertiesJSON,
		&createdFrom,
		&lastSeenServer,
		&lastSeenAt,
		&lastSeenIP,
		&lastSeenGeoRaw,
		&attributesRaw,
		&profile.CreatedAt,
		&profile.UpdatedAt,
	)
	if err != nil {
		return identity.Profile{}, err
	}
	uuid, err := identity.ParseUUID(uuidText)
	if err != nil {
		return identity.Profile{}, err
	}
	profile.UUID = uuid
	profile.Status = identity.ProfileStatus(status)
	if len(propertiesJSON) > 0 {
		if err := json.Unmarshal(propertiesJSON, &profile.ProfileProperties); err != nil {
			return identity.Profile{}, err
		}
	}
	if createdFrom != nil {
		profile.CreatedFromPassport = *createdFrom
	}
	if lastSeenServer != nil {
		profile.LastSeenServer = *lastSeenServer
	}
	if lastSeenIP != nil {
		profile.LastSeenIP = *lastSeenIP
	}
	profile.LastSeenGeo = unmarshalIPGeo(lastSeenGeoRaw)
	profile.LastSeenAt = lastSeenAt
	profile.Attributes = unmarshalAttributes(attributesRaw)
	return profile, nil
}

func scanProfileSkinRow(row playerScanner) (ProfileSkin, error) {
	var skin ProfileSkin
	err := row.Scan(
		&skin.ProfileID,
		&skin.Model,
		&skin.SkinPNG,
		&skin.SkinContentType,
		&skin.SkinSHA256,
		&skin.CapePNG,
		&skin.CapeContentType,
		&skin.CapeSHA256,
		&skin.ElytraPNG,
		&skin.ElytraContentType,
		&skin.ElytraSHA256,
		&skin.CreatedAt,
		&skin.UpdatedAt,
	)
	return skin, err
}

func scanPassportSkinRow(row playerScanner) (PassportSkin, error) {
	var skin PassportSkin
	err := row.Scan(
		&skin.PassportID,
		&skin.Model,
		&skin.SkinPNG,
		&skin.SkinContentType,
		&skin.SkinSHA256,
		&skin.CapePNG,
		&skin.CapeContentType,
		&skin.CapeSHA256,
		&skin.ElytraPNG,
		&skin.ElytraContentType,
		&skin.ElytraSHA256,
		&skin.CreatedAt,
		&skin.UpdatedAt,
	)
	return skin, err
}

func unmarshalIPGeo(raw []byte) *identity.IPGeo {
	if len(raw) == 0 {
		return nil
	}
	var geo identity.IPGeo
	if err := json.Unmarshal(raw, &geo); err != nil {
		return nil
	}
	if geo.IP == "" {
		return nil
	}
	if geo.Locales == nil {
		geo.Locales = map[string]identity.IPGeoLocale{}
	}
	return &geo
}

func unmarshalAttributes(raw []byte) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var attrs map[string]any
	if err := json.Unmarshal(raw, &attrs); err != nil || attrs == nil {
		return map[string]any{}
	}
	return attrs
}

func scanPassportCredentialRow(row playerScanner) (PassportCredential, error) {
	var credential PassportCredential
	var updatedAt *time.Time
	var lockedUntil *time.Time
	if err := row.Scan(&credential.PassportID, &credential.PasswordHash, &credential.EncryptedPassword, &credential.PasswordKeyFingerprint, &updatedAt, &credential.FailedAttempts, &lockedUntil); err != nil {
		return PassportCredential{}, err
	}
	credential.PasswordUpdatedAt = updatedAt
	credential.LockedUntil = lockedUntil
	return credential, nil
}

func scanPortalAuthCacheRow(row playerScanner) (PortalAuthCache, error) {
	var cache PortalAuthCache
	if err := row.Scan(&cache.PassportID, &cache.RemoteIP, &cache.CreatedAt, &cache.LastUsedAt, &cache.ExpiresAt); err != nil {
		return PortalAuthCache{}, err
	}
	return cache, nil
}

func scanOfflineCredentialRow(row playerScanner, credential *OfflineCredential) error {
	var updatedAt time.Time
	var lockedUntil *time.Time
	if err := row.Scan(&credential.PlayerID, &credential.PasswordHash, &credential.EncryptedPassword, &credential.PasswordKeyFingerprint, &updatedAt, &credential.FailedAttempts, &lockedUntil); err != nil {
		return err
	}
	credential.PasswordUpdatedAt = &updatedAt
	credential.LockedUntil = lockedUntil
	return nil
}

func scanAdminUserRow(row playerScanner) (AdminUser, error) {
	var user AdminUser
	err := row.Scan(
		&user.ID,
		&user.Username,
		&user.Email,
		&user.PasswordHash,
		&user.Role,
		&user.Status,
		&user.CreatedAt,
		&user.UpdatedAt,
	)
	return user, err
}

func scanAdminPasskeyRow(row playerScanner) (AdminPasskey, error) {
	var passkey AdminPasskey
	var credentialJSON []byte
	err := row.Scan(
		&passkey.ID,
		&passkey.AdminID,
		&passkey.Name,
		&credentialJSON,
		&passkey.CreatedAt,
		&passkey.LastUsedAt,
	)
	if err != nil {
		return AdminPasskey{}, err
	}
	if err := json.Unmarshal(credentialJSON, &passkey.Credential); err != nil {
		return AdminPasskey{}, err
	}
	return passkey, nil
}

func scanExternalAPITokenRow(row playerScanner) (ExternalAPIToken, error) {
	var token ExternalAPIToken
	var status string
	err := row.Scan(
		&token.ID,
		&token.Name,
		&token.TokenHash,
		&token.TokenFingerprint,
		&status,
		&token.CreatedBy,
		&token.CallCount,
		&token.LastUsedAt,
		&token.LastUsedIP,
		&token.LastUsedPath,
		&token.CreatedAt,
		&token.UpdatedAt,
	)
	token.Status = ExternalAPITokenStatus(status)
	return token, err
}

func scanTransferGrantRow(row playerScanner) (auth.TransferGrant, error) {
	var grant auth.TransferGrant
	err := scanTransferGrantRowInto(row, &grant)
	return grant, err
}

func scanTransferGrantRowInto(row playerScanner, grant *auth.TransferGrant) error {
	return row.Scan(
		&grant.ID,
		&grant.PlayerID,
		&grant.PassportID,
		&grant.ServerID,
		&grant.PortalNodeID,
		&grant.PortalSource,
		&grant.RemoteIP,
		&grant.GateNodeID,
		&grant.TokenHash,
		&grant.UUID,
		&grant.ProtocolName,
		&grant.TargetHost,
		&grant.TargetPort,
		&grant.CreatedAt,
		&grant.ExpiresAt,
		&grant.ConsumedAt,
	)
}

func optionalJSON(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	return json.RawMessage(raw)
}

func randomID(prefix string) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(raw), nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func scanNodeRow(row playerScanner) (node.Node, error) {
	var n node.Node
	var runtimeRaw []byte
	err := row.Scan(&n.ID, &n.ServerID, &n.Mode, &n.Name, &n.TokenHash, &n.TokenFingerprint, &n.InstanceFingerprint, &n.PluginVersion, &n.VelocityVersion, &n.Disabled, &runtimeRaw, &n.CreatedAt, &n.LastHeartbeatAt)
	if err != nil {
		return node.Node{}, err
	}
	n.Mode = node.NormalizeKind(n.Mode)
	if len(runtimeRaw) > 0 {
		_ = json.Unmarshal(runtimeRaw, &n.RuntimeConfig)
	}
	if n.RuntimeConfig == nil {
		n.RuntimeConfig = map[string]any{}
	}
	return n, nil
}

func scanMojangRouteRow(row playerScanner) (mojang.Route, error) {
	var route mojang.Route
	err := row.Scan(&route.ID, &route.Kind, &route.URL, &route.Weight, &route.Disabled)
	return route, err
}

func scanIPGeoSourceRow(row playerScanner) (IPGeoSource, error) {
	var source IPGeoSource
	err := row.Scan(
		&source.ID, &source.CatalogID, &source.Name, &source.Type, &source.Format, &source.DataFamily,
		&source.SourceURL, &source.GitHubRepository, &source.AssetPattern, &source.Homepage, &source.License, &source.Enabled, &source.Weight,
		&source.AutoUpdate, &source.UpdateIntervalHours, &source.StorageFilename, &source.OriginalFilename,
		&source.ContentType, &source.SHA256, &source.SizeBytes, &source.Version, &source.ETag,
		&source.LastModified, &source.Status, &source.LastError, &source.Fields, &source.SupportsIPv4,
		&source.SupportsIPv6, &source.LastCheckedAt, &source.LastUpdatedAt, &source.NextCheckAt,
		&source.CreatedAt, &source.UpdatedAt,
	)
	return source, err
}

func scanCDNAssetRow(row playerScanner) (CDNAsset, error) {
	var asset CDNAsset
	err := row.Scan(
		&asset.ID,
		&asset.Name,
		&asset.Filename,
		&asset.ContentType,
		&asset.StorageFilename,
		&asset.SizeBytes,
		&asset.SHA1,
		&asset.SHA256,
		&asset.CreatedAt,
		&asset.UpdatedAt,
	)
	return asset, err
}

func scanCDNNodeStatusRow(row playerScanner) (CDNNodeStatus, error) {
	var status CDNNodeStatus
	var geoRaw []byte
	err := row.Scan(
		&status.NodeID,
		&status.ObservedIP,
		&geoRaw,
		&status.ManifestRevision,
		&status.CachedAssets,
		&status.CachedAssetIDs,
		&status.CachedBytes,
		&status.ActiveTransfers,
		&status.ActiveDeliveryIDs,
		&status.EgressBytesPerSecond,
		&status.CompletedTransfers,
		&status.FailedTransfers,
		&status.LastSyncAt,
		&status.LastSyncError,
		&status.Reachable,
		&status.ProbeLatencyMillis,
		&status.ProbeError,
		&status.LastProbeAt,
		&status.ReportedAt,
		&status.UpdatedAt,
	)
	status.Geo = unmarshalIPGeo(geoRaw)
	return status, err
}

func scanCDNDeliveryRow(row playerScanner) (CDNDelivery, error) {
	var delivery CDNDelivery
	var geoRaw []byte
	err := row.Scan(
		&delivery.ID,
		&delivery.AssetID,
		&delivery.NodeID,
		&delivery.PassportID,
		&delivery.ProfileID,
		&delivery.ServerID,
		&delivery.PlayerIP,
		&geoRaw,
		&delivery.Status,
		&delivery.ClientStatus,
		&delivery.BytesDelivered,
		&delivery.LastError,
		&delivery.CreatedAt,
		&delivery.ExpiresAt,
		&delivery.StartedAt,
		&delivery.CompletedAt,
		&delivery.UpdatedAt,
	)
	delivery.PlayerGeo = unmarshalIPGeo(geoRaw)
	return delivery, err
}

func scanPresenceRow(row playerScanner) (PlayerPresence, error) {
	var presence PlayerPresence
	err := row.Scan(
		&presence.ID,
		&presence.PassportID,
		&presence.ProfileID,
		&presence.ServerID,
		&presence.NodeID,
		&presence.ProtocolName,
		&presence.UUID,
		&presence.RemoteAddr,
		&presence.ConnectedAt,
		&presence.LastSeenAt,
		&presence.EndedAt,
		&presence.EndReason,
	)
	return presence, err
}

func scanNodeActionRow(row playerScanner) (NodeAction, error) {
	var action NodeAction
	var actionType string
	err := row.Scan(
		&action.ID,
		&action.NodeID,
		&actionType,
		&action.PresenceID,
		&action.PassportID,
		&action.ProfileID,
		&action.UUID,
		&action.ProtocolName,
		&action.Reason,
		&action.CreatedAt,
		&action.ExpiresAt,
		&action.AckedAt,
	)
	action.Type = NodeActionType(actionType)
	return action, err
}

func scanBanRow(row playerScanner) (PlayerBan, error) {
	var ban PlayerBan
	err := row.Scan(
		&ban.ID,
		&ban.Scope,
		&ban.TargetID,
		&ban.Reason,
		&ban.CreatedBy,
		&ban.CreatedAt,
		&ban.ExpiresAt,
		&ban.RevokedBy,
		&ban.RevokedAt,
		&ban.RevokeReason,
	)
	return ban, err
}

func scanDownstreamServerRow(row playerScanner) (DownstreamServer, error) {
	var server DownstreamServer
	var themeRaw []byte
	var configRaw []byte
	err := row.Scan(
		&server.ID,
		&server.Slug,
		&server.DisplayName,
		&server.Status,
		&server.RegistrationOpen,
		&themeRaw,
		&configRaw,
		&server.ExtensionProviders,
		&server.CreatedAt,
		&server.UpdatedAt,
	)
	if err != nil {
		return DownstreamServer{}, err
	}
	if len(themeRaw) > 0 {
		if err := json.Unmarshal(themeRaw, &server.PortalTheme); err != nil {
			return DownstreamServer{}, err
		}
	}
	if len(configRaw) > 0 {
		if err := json.Unmarshal(configRaw, &server.PortalConfig); err != nil {
			return DownstreamServer{}, err
		}
	}
	return normalizeDownstreamServer(server), nil
}

func scanDownstreamServerStatusRow(row playerScanner) (DownstreamServerStatus, error) {
	var status DownstreamServerStatus
	err := row.Scan(
		&status.ServerID,
		&status.NodeID,
		&status.OnlinePlayers,
		&status.MaxPlayers,
		&status.Source,
		&status.ReportedAt,
		&status.UpdatedAt,
	)
	return status, err
}

func scanDownstreamServerPrivilegedPassportRow(row playerScanner) (DownstreamServerPrivilegedPassport, error) {
	var allow DownstreamServerPrivilegedPassport
	var uuidText string
	var kind string
	var rawOfflineName *string
	var status string
	var skinSource string
	var registrationServer *string
	var lastSeenServer *string
	var lastSeenAt *time.Time
	var lastSeenIP *string
	var lastSeenGeoRaw []byte
	err := row.Scan(
		&allow.ServerID,
		&allow.PassportID,
		&allow.Privileges,
		&allow.CreatedBy,
		&allow.CreatedAt,
		&uuidText,
		&kind,
		&uuidText,
		&allow.Passport.Username,
		&allow.Passport.UsernameNormalized,
		&rawOfflineName,
		&status,
		&skinSource,
		&registrationServer,
		&lastSeenServer,
		&lastSeenAt,
		&lastSeenIP,
		&lastSeenGeoRaw,
		&allow.Passport.CreatedAt,
		&allow.Passport.UpdatedAt,
	)
	if err != nil {
		return DownstreamServerPrivilegedPassport{}, err
	}
	uuid, err := identity.ParseUUID(uuidText)
	if err != nil {
		return DownstreamServerPrivilegedPassport{}, err
	}
	allow.Passport.UUID = uuid
	allow.Passport.ID = uuid.String()
	allow.Passport.Kind = identity.PassportKind(kind)
	allow.Passport.Status = identity.PassportStatus(status)
	allow.Passport.SkinSource = NormalizePassportSkinSource(allow.Passport.Kind, skinSource)
	if allow.Passport.Kind == identity.PassportKindPremium {
		premiumUUID := uuid
		allow.Passport.PremiumUUID = &premiumUUID
	}
	if rawOfflineName != nil {
		allow.Passport.RawOfflineName = *rawOfflineName
	}
	if registrationServer != nil {
		allow.Passport.RegistrationServer = *registrationServer
	}
	if lastSeenServer != nil {
		allow.Passport.LastSeenServer = *lastSeenServer
	}
	allow.Passport.LastSeenAt = lastSeenAt
	if lastSeenIP != nil {
		allow.Passport.LastSeenIP = *lastSeenIP
	}
	if len(lastSeenGeoRaw) > 0 {
		_ = json.Unmarshal(lastSeenGeoRaw, &allow.Passport.LastSeenGeo)
	}
	return allow, nil
}

func scanLimboBlueprintRow(row playerScanner) (LimboBlueprint, error) {
	var blueprint LimboBlueprint
	var previewRaw []byte
	var configRaw []byte
	err := row.Scan(
		&blueprint.ID,
		&blueprint.Name,
		&blueprint.Description,
		&blueprint.Filename,
		&blueprint.ContentType,
		&blueprint.SizeBytes,
		&blueprint.SHA256,
		&blueprint.Schematic,
		&previewRaw,
		&configRaw,
		&blueprint.CreatedAt,
		&blueprint.UpdatedAt,
	)
	if err != nil {
		return LimboBlueprint{}, err
	}
	if len(previewRaw) > 0 {
		if err := json.Unmarshal(previewRaw, &blueprint.Preview); err != nil {
			return LimboBlueprint{}, err
		}
	}
	if blueprint.Preview == nil {
		blueprint.Preview = map[string]any{}
	}
	if len(configRaw) > 0 {
		if err := json.Unmarshal(configRaw, &blueprint.Config); err != nil {
			return LimboBlueprint{}, err
		}
	}
	if blueprint.Config == nil {
		blueprint.Config = map[string]any{}
	}
	return cloneLimboBlueprint(blueprint), nil
}

func scanLimboProtocolBundleRow(row playerScanner) (LimboProtocolBundle, error) {
	var bundle LimboProtocolBundle
	err := row.Scan(
		&bundle.NodeID,
		&bundle.Name,
		&bundle.Version,
		&bundle.Filename,
		&bundle.ContentType,
		&bundle.SizeBytes,
		&bundle.SHA256,
		&bundle.Protocols,
		&bundle.MinecraftVersions,
		&bundle.Archive,
		&bundle.CreatedAt,
		&bundle.UpdatedAt,
	)
	if err != nil {
		return LimboProtocolBundle{}, err
	}
	return cloneLimboProtocolBundle(bundle), nil
}

func scanLimboProtocolStatusRow(row playerScanner) (LimboProtocolStatus, error) {
	var status LimboProtocolStatus
	err := row.Scan(
		&status.NodeID,
		&status.Name,
		&status.Version,
		&status.SHA256,
		&status.Protocols,
		&status.MinecraftVersions,
		&status.LastError,
		&status.ReportedAt,
		&status.UpdatedAt,
	)
	if err != nil {
		return LimboProtocolStatus{}, err
	}
	return cloneLimboProtocolStatus(status), nil
}

func scanVelocityRuntimeReleaseRow(row playerScanner) (VelocityRuntimeRelease, error) {
	var release VelocityRuntimeRelease
	err := row.Scan(
		&release.ID,
		&release.Version,
		&release.APIVersion,
		&release.Entrypoint,
		&release.Filename,
		&release.ContentType,
		&release.SizeBytes,
		&release.SHA256,
		&release.Artifact,
		&release.CreatedAt,
		&release.UpdatedAt,
	)
	if err != nil {
		return VelocityRuntimeRelease{}, err
	}
	return cloneVelocityRuntimeRelease(release), nil
}

func scanVelocityRuntimeStatusRow(row playerScanner) (VelocityRuntimeStatus, error) {
	var status VelocityRuntimeStatus
	err := row.Scan(
		&status.NodeID,
		&status.State,
		&status.APIVersion,
		&status.Version,
		&status.SHA256,
		&status.TargetVersion,
		&status.TargetSHA256,
		&status.LastError,
		&status.ReportedAt,
		&status.UpdatedAt,
	)
	return status, err
}

func scanExtensionPlayerDataRow(row playerScanner) (ExtensionPlayerData, error) {
	var data ExtensionPlayerData
	var schemaRaw []byte
	var valuesRaw []byte
	var visibility string
	err := row.Scan(
		&data.ID,
		&data.ServerID,
		&data.PlayerID,
		&data.Provider,
		&schemaRaw,
		&valuesRaw,
		&visibility,
		&data.Source,
		&data.CreatedAt,
		&data.UpdatedAt,
	)
	if err != nil {
		return ExtensionPlayerData{}, err
	}
	data.Visibility = extensions.Visibility(visibility)
	if err := json.Unmarshal(schemaRaw, &data.Schema); err != nil {
		return ExtensionPlayerData{}, err
	}
	if err := json.Unmarshal(valuesRaw, &data.Values); err != nil {
		return ExtensionPlayerData{}, err
	}
	return data, nil
}

func scanSessionRow(row playerScanner) (auth.Session, error) {
	var session auth.Session
	var kind string
	var selectedProfileID *string
	err := row.Scan(
		&session.ID,
		&kind,
		&session.SubjectID,
		&selectedProfileID,
		&session.CSRFToken,
		&session.CreatedAt,
		&session.ExpiresAt,
	)
	session.Kind = auth.SessionKind(kind)
	if selectedProfileID != nil {
		session.SelectedProfileID = *selectedProfileID
	}
	return session, err
}

func scanPortalLinkRow(row playerScanner) (auth.PortalLink, error) {
	var link auth.PortalLink
	var kind string
	var status string
	var suggestedProfileID *string
	var serverID *string
	var issuedByNodeID *string
	err := row.Scan(
		&link.ID,
		&kind,
		&link.PlayerID,
		&suggestedProfileID,
		&serverID,
		&issuedByNodeID,
		&link.TokenHash,
		&status,
		&link.CreatedAt,
		&link.ExpiresAt,
		&link.UsedAt,
		&link.RevokedAt,
	)
	link.Kind = auth.PortalLinkKind(kind)
	link.Status = auth.PortalLinkStatus(status)
	if suggestedProfileID != nil {
		link.SuggestedProfileID = *suggestedProfileID
	}
	if serverID != nil {
		link.ServerID = *serverID
	}
	if issuedByNodeID != nil {
		link.IssuedByNodeID = *issuedByNodeID
	}
	return link, err
}

func nullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

func defaultContentType(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "image/png"
	}
	return value
}

func normalizeSkinModel(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), "slim") {
		return "slim"
	}
	return "wide"
}

func normalizeSkinSource(value string) string {
	switch strings.TrimSpace(value) {
	case "mojang", "custom", "passport", "none":
		return strings.TrimSpace(value)
	default:
		return "none"
	}
}

func marshalNullableGeo(geo *identity.IPGeo) (any, error) {
	if geo == nil {
		return nil, nil
	}
	raw, err := json.Marshal(geo)
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

func detailString(details map[string]any, key string) string {
	if details == nil {
		return ""
	}
	switch value := details[key].(type) {
	case string:
		return strings.TrimSpace(value)
	case fmt.Stringer:
		return strings.TrimSpace(value.String())
	default:
		return ""
	}
}

func detailJSON(details map[string]any, key string) any {
	if details == nil || details[key] == nil {
		return nil
	}
	raw, err := json.Marshal(details[key])
	if err != nil {
		return nil
	}
	return string(raw)
}

const postgresSchema = `
CREATE TABLE IF NOT EXISTS passports (
	uuid text PRIMARY KEY,
	kind text NOT NULL CHECK (kind IN ('premium', 'offline')),
	username text NOT NULL,
	username_normalized text NOT NULL,
	raw_offline_name text,
	status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'locked', 'pending_verification', 'deleted')),
	skin_source text NOT NULL DEFAULT 'upstream' CHECK (skin_source IN ('upstream', 'custom')),
	registration_server_id text,
	last_seen_server_id text,
	last_seen_at timestamptz,
	last_seen_ip text,
	last_seen_geo jsonb,
	attributes jsonb NOT NULL DEFAULT '{}'::jsonb,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now(),
	CONSTRAINT offline_passport_has_raw_name CHECK (kind != 'offline' OR raw_offline_name IS NOT NULL),
	CONSTRAINT premium_passport_has_no_raw_name CHECK (kind != 'premium' OR raw_offline_name IS NULL)
);

CREATE UNIQUE INDEX IF NOT EXISTS passports_offline_username_unique
	ON passports (username_normalized)
	WHERE kind = 'offline';

ALTER TABLE passports ADD COLUMN IF NOT EXISTS last_seen_ip text;
ALTER TABLE passports ADD COLUMN IF NOT EXISTS last_seen_geo jsonb;
ALTER TABLE passports ADD COLUMN IF NOT EXISTS skin_source text NOT NULL DEFAULT 'upstream';
ALTER TABLE passports ADD COLUMN IF NOT EXISTS attributes jsonb NOT NULL DEFAULT '{}'::jsonb;
UPDATE passports SET skin_source = 'upstream' WHERE skin_source IS NULL OR skin_source = '' OR skin_source IN ('mojang', 'default');
CREATE INDEX IF NOT EXISTS passports_attributes_gin_idx ON passports USING gin (attributes);

CREATE TABLE IF NOT EXISTS profiles (
	uuid text PRIMARY KEY,
	protocol_name text NOT NULL,
	normalized_name text NOT NULL,
	display_name text NOT NULL,
	status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'locked', 'archived')),
	skin_source text NOT NULL DEFAULT 'passport',
	profile_properties jsonb NOT NULL DEFAULT '[]'::jsonb,
	created_from_passport_id text REFERENCES passports(uuid) ON DELETE SET NULL,
	last_seen_server_id text,
	last_seen_at timestamptz,
	last_seen_ip text,
	last_seen_geo jsonb,
	attributes jsonb NOT NULL DEFAULT '{}'::jsonb,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS profile_passport_links (
	profile_id text NOT NULL REFERENCES profiles(uuid) ON DELETE CASCADE,
	passport_id text NOT NULL REFERENCES passports(uuid) ON DELETE CASCADE,
	is_primary boolean NOT NULL DEFAULT false,
	linked_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (profile_id, passport_id)
);

DO $$
DECLARE
	primary_constraint text;
	primary_definition text;
BEGIN
	SELECT conname, pg_get_constraintdef(oid)
	INTO primary_constraint, primary_definition
	FROM pg_constraint
	WHERE conrelid = 'profile_passport_links'::regclass AND contype = 'p';
	IF primary_definition IS DISTINCT FROM 'PRIMARY KEY (profile_id, passport_id)' THEN
		IF primary_constraint IS NOT NULL THEN
			EXECUTE format('ALTER TABLE profile_passport_links DROP CONSTRAINT %I', primary_constraint);
		END IF;
		ALTER TABLE profile_passport_links
			ADD CONSTRAINT profile_passport_links_pkey PRIMARY KEY (profile_id, passport_id);
	END IF;
END $$;

CREATE INDEX IF NOT EXISTS profile_passport_links_passport_idx ON profile_passport_links (passport_id);
CREATE UNIQUE INDEX IF NOT EXISTS profile_passport_links_primary_unique
	ON profile_passport_links (passport_id)
	WHERE is_primary = true;

ALTER TABLE profiles ADD COLUMN IF NOT EXISTS last_seen_ip text;
ALTER TABLE profiles ADD COLUMN IF NOT EXISTS last_seen_geo jsonb;
ALTER TABLE profiles ADD COLUMN IF NOT EXISTS attributes jsonb NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE profiles DROP CONSTRAINT IF EXISTS profiles_normalized_name_key;
DROP INDEX IF EXISTS profiles_normalized_name_key;
CREATE INDEX IF NOT EXISTS profiles_normalized_name_idx ON profiles (normalized_name);
CREATE INDEX IF NOT EXISTS profiles_attributes_gin_idx ON profiles USING gin (attributes);

CREATE TABLE IF NOT EXISTS profile_skins (
	profile_id text PRIMARY KEY REFERENCES profiles(uuid) ON DELETE CASCADE,
	model text NOT NULL DEFAULT 'wide' CHECK (model IN ('slim', 'wide')),
	skin_png bytea NOT NULL,
	skin_content_type text NOT NULL DEFAULT 'image/png',
	skin_sha256 text NOT NULL,
	cape_png bytea,
	cape_content_type text,
	cape_sha256 text,
	elytra_png bytea,
	elytra_content_type text,
	elytra_sha256 text,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE profile_skins ADD COLUMN IF NOT EXISTS elytra_png bytea;
ALTER TABLE profile_skins ADD COLUMN IF NOT EXISTS elytra_content_type text;
ALTER TABLE profile_skins ADD COLUMN IF NOT EXISTS elytra_sha256 text;

CREATE TABLE IF NOT EXISTS passport_skins (
	passport_id text PRIMARY KEY REFERENCES passports(uuid) ON DELETE CASCADE,
	model text NOT NULL DEFAULT 'wide' CHECK (model IN ('slim', 'wide')),
	skin_png bytea NOT NULL,
	skin_content_type text NOT NULL DEFAULT 'image/png',
	skin_sha256 text NOT NULL,
	cape_png bytea,
	cape_content_type text,
	cape_sha256 text,
	elytra_png bytea,
	elytra_content_type text,
	elytra_sha256 text,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS offline_passport_credentials (
	passport_id text PRIMARY KEY REFERENCES passports(uuid) ON DELETE CASCADE,
	password_hash text NOT NULL,
	encrypted_password text NOT NULL DEFAULT '',
	password_key_fingerprint text NOT NULL DEFAULT '',
	failed_attempts integer NOT NULL DEFAULT 0,
	locked_until timestamptz,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE offline_passport_credentials ADD COLUMN IF NOT EXISTS encrypted_password text NOT NULL DEFAULT '';
ALTER TABLE offline_passport_credentials ADD COLUMN IF NOT EXISTS password_key_fingerprint text NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS portal_auth_cache (
	passport_id text NOT NULL REFERENCES passports(uuid) ON DELETE CASCADE,
	remote_ip text NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	last_used_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL,
	PRIMARY KEY (passport_id, remote_ip)
);

CREATE INDEX IF NOT EXISTS portal_auth_cache_expires_at_idx ON portal_auth_cache (expires_at);

CREATE TABLE IF NOT EXISTS web_sessions (
	id text PRIMARY KEY,
	kind text NOT NULL CHECK (kind IN ('admin', 'player')),
	subject_id text NOT NULL,
	selected_profile_id text,
	csrf_token_hash text NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL
);

ALTER TABLE web_sessions ADD COLUMN IF NOT EXISTS selected_profile_id text;
CREATE INDEX IF NOT EXISTS web_sessions_expires_at_idx ON web_sessions (expires_at);

CREATE TABLE IF NOT EXISTS portal_login_links (
	id text PRIMARY KEY,
	kind text NOT NULL CHECK (kind IN ('premium', 'offline')),
	player_id text NOT NULL,
	suggested_profile_id text,
	server_id text,
	issued_by_node_id text,
	token_hash text NOT NULL UNIQUE,
	status text NOT NULL CHECK (status IN ('active', 'used', 'revoked')),
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL,
	used_at timestamptz,
	revoked_at timestamptz
);

ALTER TABLE portal_login_links ADD COLUMN IF NOT EXISTS suggested_profile_id text;
ALTER TABLE portal_login_links ADD COLUMN IF NOT EXISTS issued_by_node_id text;
ALTER TABLE portal_login_links ADD COLUMN IF NOT EXISTS revoked_at timestamptz;
CREATE INDEX IF NOT EXISTS portal_login_links_token_hash_idx ON portal_login_links (token_hash);
CREATE INDEX IF NOT EXISTS portal_login_links_expires_at_idx ON portal_login_links (expires_at);
CREATE INDEX IF NOT EXISTS portal_login_links_player_idx ON portal_login_links (player_id, created_at DESC);

CREATE TABLE IF NOT EXISTS audit_events (
	id bigserial PRIMARY KEY,
	occurred_at timestamptz NOT NULL DEFAULT now(),
	schema_version integer NOT NULL DEFAULT 1,
	category text,
	outcome text,
	source text,
	session_id text,
	correlation_id text,
	actor_type text NOT NULL,
	actor_id text,
	target_type text NOT NULL,
	target_id text,
	event_type text NOT NULL,
	client_ip text,
	client_geo jsonb,
	request_id text,
	path text,
	method text,
	details jsonb NOT NULL DEFAULT '{}'::jsonb
);

ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS schema_version integer NOT NULL DEFAULT 1;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS category text;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS outcome text;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS source text;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS session_id text;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS correlation_id text;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS client_ip text;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS client_geo jsonb;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS request_id text;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS path text;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS method text;
CREATE INDEX IF NOT EXISTS audit_events_event_type_idx ON audit_events (event_type);
CREATE INDEX IF NOT EXISTS audit_events_category_idx ON audit_events (category);
CREATE INDEX IF NOT EXISTS audit_events_outcome_idx ON audit_events (outcome);
CREATE INDEX IF NOT EXISTS audit_events_client_ip_idx ON audit_events (client_ip);
CREATE INDEX IF NOT EXISTS audit_events_request_id_idx ON audit_events (request_id);
CREATE INDEX IF NOT EXISTS audit_events_session_id_idx ON audit_events (session_id);
CREATE INDEX IF NOT EXISTS audit_events_correlation_id_idx ON audit_events (correlation_id);
CREATE INDEX IF NOT EXISTS audit_events_details_gin_idx ON audit_events USING gin (details);

CREATE TABLE IF NOT EXISTS admin_roles (
	id text PRIMARY KEY,
	name text NOT NULL,
	description text NOT NULL DEFAULT '',
	permissions text[] NOT NULL DEFAULT ARRAY[]::text[],
	system boolean NOT NULL DEFAULT false,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS admin_users (
	id text PRIMARY KEY,
	username text NOT NULL UNIQUE,
	email text UNIQUE,
	password_hash text NOT NULL,
	role_id text NOT NULL,
	status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS admin_profiles (
	admin_id text PRIMARY KEY,
	username text NOT NULL,
	email text,
	avatar_url text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS admin_security (
	admin_id text PRIMARY KEY,
	totp_enabled boolean NOT NULL DEFAULT false,
	totp_secret text,
	mfa_requirement text NOT NULL DEFAULT 'new_device' CHECK (mfa_requirement IN ('new_device', 'always')),
	preferred_locale text NOT NULL DEFAULT 'system',
	preferred_theme text NOT NULL DEFAULT 'system',
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS admin_passkeys (
	id text PRIMARY KEY,
	admin_id text NOT NULL,
	name text NOT NULL,
	credential_id bytea NOT NULL UNIQUE,
	credential_json jsonb NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	last_used_at timestamptz
);

CREATE INDEX IF NOT EXISTS admin_passkeys_admin_id_idx ON admin_passkeys (admin_id);

CREATE TABLE IF NOT EXISTS pending_admin_mfa (
	id text PRIMARY KEY,
	admin_id text NOT NULL,
	webauthn_session_json jsonb,
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS pending_admin_mfa_expires_at_idx ON pending_admin_mfa (expires_at);

CREATE TABLE IF NOT EXISTS admin_trusted_devices (
	id text PRIMARY KEY,
	admin_id text NOT NULL,
	token_hash text NOT NULL UNIQUE,
	user_agent text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS admin_trusted_devices_admin_id_idx ON admin_trusted_devices (admin_id);
CREATE INDEX IF NOT EXISTS admin_trusted_devices_expires_at_idx ON admin_trusted_devices (expires_at);

CREATE TABLE IF NOT EXISTS admin_password_resets (
	id text PRIMARY KEY,
	admin_id text NOT NULL,
	token_hash text NOT NULL UNIQUE,
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL,
	used_at timestamptz
);

CREATE INDEX IF NOT EXISTS admin_password_resets_admin_id_idx ON admin_password_resets (admin_id);
CREATE INDEX IF NOT EXISTS admin_password_resets_expires_at_idx ON admin_password_resets (expires_at);
CREATE INDEX IF NOT EXISTS admin_password_resets_unused_idx ON admin_password_resets (token_hash)
	WHERE used_at IS NULL;

CREATE TABLE IF NOT EXISTS external_api_tokens (
	id text PRIMARY KEY,
	name text NOT NULL,
	token_hash text NOT NULL UNIQUE,
	token_fingerprint text NOT NULL,
	status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled', 'revoked')),
	created_by text NOT NULL DEFAULT '',
	call_count bigint NOT NULL DEFAULT 0,
	last_used_at timestamptz,
	last_used_ip text NOT NULL DEFAULT '',
	last_used_path text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS external_api_tokens_status_idx ON external_api_tokens (status);
CREATE INDEX IF NOT EXISTS external_api_tokens_created_at_idx ON external_api_tokens (created_at DESC);
CREATE INDEX IF NOT EXISTS external_api_tokens_last_used_at_idx ON external_api_tokens (last_used_at DESC);

CREATE TABLE IF NOT EXISTS limbo_blueprints (
	id text PRIMARY KEY,
	name text NOT NULL,
	description text NOT NULL DEFAULT '',
	filename text NOT NULL DEFAULT '',
	content_type text NOT NULL DEFAULT 'application/octet-stream',
	size_bytes bigint NOT NULL DEFAULT 0,
	sha256 text NOT NULL DEFAULT '',
	schematic bytea NOT NULL,
	preview jsonb NOT NULL DEFAULT '{}'::jsonb,
	config jsonb NOT NULL DEFAULT '{}'::jsonb,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS limbo_blueprints_updated_at_idx ON limbo_blueprints (updated_at DESC);

CREATE TABLE IF NOT EXISTS velocity_nodes (
	id text PRIMARY KEY,
	server_id text NOT NULL DEFAULT '',
	mode text NOT NULL DEFAULT 'downstream_velocity',
	name text NOT NULL,
	token_hash text NOT NULL,
	token_fingerprint text NOT NULL,
	disabled boolean NOT NULL DEFAULT false,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now(),
	last_heartbeat_at timestamptz
);

ALTER TABLE velocity_nodes ADD COLUMN IF NOT EXISTS server_id text NOT NULL DEFAULT '';
ALTER TABLE velocity_nodes ADD COLUMN IF NOT EXISTS mode text NOT NULL DEFAULT 'downstream_velocity';
UPDATE velocity_nodes SET mode = 'limbo_portal' WHERE mode = 'portal';
UPDATE velocity_nodes SET mode = 'downstream_velocity' WHERE mode = 'gate';
ALTER TABLE velocity_nodes ALTER COLUMN server_id SET DEFAULT '';
UPDATE velocity_nodes SET server_id = '' WHERE mode = 'limbo_portal' AND server_id = 'default';
ALTER TABLE velocity_nodes ADD COLUMN IF NOT EXISTS instance_fingerprint text NOT NULL DEFAULT '';
ALTER TABLE velocity_nodes ADD COLUMN IF NOT EXISTS plugin_version text NOT NULL DEFAULT '';
ALTER TABLE velocity_nodes ADD COLUMN IF NOT EXISTS velocity_version text NOT NULL DEFAULT '';
ALTER TABLE velocity_nodes ADD COLUMN IF NOT EXISTS runtime_config jsonb NOT NULL DEFAULT '{}'::jsonb;
CREATE UNIQUE INDEX IF NOT EXISTS velocity_nodes_instance_fingerprint_unique
	ON velocity_nodes (instance_fingerprint)
	WHERE instance_fingerprint <> '';

CREATE TABLE IF NOT EXISTS limbo_protocol_bundles (
	node_id text PRIMARY KEY REFERENCES velocity_nodes(id) ON DELETE CASCADE,
	name text NOT NULL,
	version text NOT NULL,
	filename text NOT NULL DEFAULT 'protocols.zip',
	content_type text NOT NULL DEFAULT 'application/zip',
	size_bytes bigint NOT NULL CHECK (size_bytes > 0),
	sha256 text NOT NULL,
	protocols integer[] NOT NULL DEFAULT ARRAY[]::integer[],
	minecraft_versions text[] NOT NULL DEFAULT ARRAY[]::text[],
	archive bytea NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS limbo_protocol_status (
	node_id text PRIMARY KEY REFERENCES velocity_nodes(id) ON DELETE CASCADE,
	name text NOT NULL DEFAULT '',
	version text NOT NULL DEFAULT '',
	sha256 text NOT NULL DEFAULT '',
	protocols integer[] NOT NULL DEFAULT ARRAY[]::integer[],
	minecraft_versions text[] NOT NULL DEFAULT ARRAY[]::text[],
	last_error text NOT NULL DEFAULT '',
	reported_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS velocity_runtime_releases (
	id text PRIMARY KEY,
	version text NOT NULL,
	api_version integer NOT NULL CHECK (api_version > 0),
	entrypoint text NOT NULL,
	filename text NOT NULL DEFAULT 'authman-runtime.jar',
	content_type text NOT NULL DEFAULT 'application/java-archive',
	size_bytes bigint NOT NULL CHECK (size_bytes > 0),
	sha256 text NOT NULL UNIQUE,
	artifact bytea NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS velocity_runtime_status (
	node_id text PRIMARY KEY REFERENCES velocity_nodes(id) ON DELETE CASCADE,
	state text NOT NULL DEFAULT 'not_loaded',
	api_version integer NOT NULL DEFAULT 0,
	version text NOT NULL DEFAULT '',
	sha256 text NOT NULL DEFAULT '',
	target_version text NOT NULL DEFAULT '',
	target_sha256 text NOT NULL DEFAULT '',
	last_error text NOT NULL DEFAULT '',
	reported_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS mojang_routes (
	id text PRIMARY KEY,
	kind text NOT NULL CHECK (kind IN ('http', 'socks5')),
	url text NOT NULL,
	weight integer NOT NULL DEFAULT 1,
	disabled boolean NOT NULL DEFAULT false,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS system_settings (
	key text PRIMARY KEY,
	value jsonb NOT NULL DEFAULT '{}'::jsonb,
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS ip_geo_sources (
	id text PRIMARY KEY,
	catalog_id text NOT NULL DEFAULT '',
	name text NOT NULL,
	source_type text NOT NULL CHECK (source_type IN ('upload', 'url', 'github_release')),
	format text NOT NULL DEFAULT '',
	data_family text NOT NULL DEFAULT '',
	source_url text NOT NULL DEFAULT '',
	github_repository text NOT NULL DEFAULT '',
	asset_pattern text NOT NULL DEFAULT '',
	homepage text NOT NULL DEFAULT '',
	license text NOT NULL DEFAULT '',
	enabled boolean NOT NULL DEFAULT true,
	weight integer NOT NULL DEFAULT 1 CHECK (weight BETWEEN 1 AND 100),
	auto_update boolean NOT NULL DEFAULT false,
	update_interval_hours integer NOT NULL DEFAULT 24 CHECK (update_interval_hours BETWEEN 1 AND 8760),
	storage_filename text NOT NULL DEFAULT '',
	original_filename text NOT NULL DEFAULT '',
	content_type text NOT NULL DEFAULT '',
	sha256 text NOT NULL DEFAULT '',
	size_bytes bigint NOT NULL DEFAULT 0,
	version text NOT NULL DEFAULT '',
	etag text NOT NULL DEFAULT '',
	last_modified text NOT NULL DEFAULT '',
	status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'updating', 'ready', 'error')),
	last_error text NOT NULL DEFAULT '',
	fields text[] NOT NULL DEFAULT ARRAY[]::text[],
	supports_ipv4 boolean NOT NULL DEFAULT false,
	supports_ipv6 boolean NOT NULL DEFAULT false,
	last_checked_at timestamptz,
	last_updated_at timestamptz,
	next_check_at timestamptz,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS ip_geo_sources_due_idx
	ON ip_geo_sources (next_check_at)
	WHERE auto_update = true;

CREATE TABLE IF NOT EXISTS cdn_assets (
	id text PRIMARY KEY,
	name text NOT NULL,
	filename text NOT NULL,
	content_type text NOT NULL DEFAULT 'application/zip',
	storage_filename text NOT NULL,
	size_bytes bigint NOT NULL CHECK (size_bytes >= 0),
	sha1 text NOT NULL,
	sha256 text NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS cdn_assets_updated_at_idx ON cdn_assets (updated_at DESC);

CREATE TABLE IF NOT EXISTS cdn_node_status (
	node_id text PRIMARY KEY REFERENCES velocity_nodes(id) ON DELETE CASCADE,
	observed_ip text NOT NULL DEFAULT '',
	geo jsonb,
	manifest_revision text NOT NULL DEFAULT '',
	cached_assets integer NOT NULL DEFAULT 0 CHECK (cached_assets >= 0),
	cached_asset_ids text[] NOT NULL DEFAULT ARRAY[]::text[],
	cached_bytes bigint NOT NULL DEFAULT 0 CHECK (cached_bytes >= 0),
	active_transfers integer NOT NULL DEFAULT 0 CHECK (active_transfers >= 0),
	active_delivery_ids text[] NOT NULL DEFAULT ARRAY[]::text[],
	egress_bytes_per_second bigint NOT NULL DEFAULT 0 CHECK (egress_bytes_per_second >= 0),
	completed_transfers bigint NOT NULL DEFAULT 0 CHECK (completed_transfers >= 0),
	failed_transfers bigint NOT NULL DEFAULT 0 CHECK (failed_transfers >= 0),
	last_sync_at timestamptz,
	last_sync_error text NOT NULL DEFAULT '',
	reachable boolean NOT NULL DEFAULT false,
	probe_latency_millis bigint NOT NULL DEFAULT 0 CHECK (probe_latency_millis >= 0),
	probe_error text NOT NULL DEFAULT '',
	last_probe_at timestamptz,
	reported_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE cdn_node_status ADD COLUMN IF NOT EXISTS cached_asset_ids text[] NOT NULL DEFAULT ARRAY[]::text[];
ALTER TABLE cdn_node_status ADD COLUMN IF NOT EXISTS active_delivery_ids text[] NOT NULL DEFAULT ARRAY[]::text[];
ALTER TABLE cdn_node_status ADD COLUMN IF NOT EXISTS probe_error text NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS cdn_node_status_reported_at_idx ON cdn_node_status (reported_at DESC);

CREATE TABLE IF NOT EXISTS cdn_deliveries (
	id text PRIMARY KEY,
	asset_id text NOT NULL,
	node_id text NOT NULL,
	passport_id text NOT NULL DEFAULT '',
	profile_id text NOT NULL DEFAULT '',
	server_id text NOT NULL DEFAULT '',
	player_ip text NOT NULL DEFAULT '',
	player_geo jsonb,
	status text NOT NULL DEFAULT 'reserved',
	client_status text NOT NULL DEFAULT '',
	bytes_delivered bigint NOT NULL DEFAULT 0 CHECK (bytes_delivered >= 0),
	last_error text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL,
	started_at timestamptz,
	completed_at timestamptz,
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS cdn_deliveries_node_created_idx ON cdn_deliveries (node_id, created_at DESC);
CREATE INDEX IF NOT EXISTS cdn_deliveries_profile_created_idx ON cdn_deliveries (profile_id, created_at DESC);
CREATE INDEX IF NOT EXISTS cdn_deliveries_status_expires_idx ON cdn_deliveries (status, expires_at);
CREATE INDEX IF NOT EXISTS cdn_deliveries_node_active_idx
	ON cdn_deliveries (node_id, expires_at, created_at)
	WHERE status IN ('reserved', 'started');
CREATE INDEX IF NOT EXISTS cdn_deliveries_asset_active_idx
	ON cdn_deliveries (asset_id, status)
	WHERE status IN ('reserved', 'started');

CREATE TABLE IF NOT EXISTS passport_premium_textures (
	passport_id text PRIMARY KEY REFERENCES passports(uuid) ON DELETE CASCADE,
	properties jsonb NOT NULL DEFAULT '[]'::jsonb,
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS player_presences (
	id text PRIMARY KEY,
	passport_id text NOT NULL REFERENCES passports(uuid) ON DELETE CASCADE,
	profile_id text NOT NULL REFERENCES profiles(uuid) ON DELETE CASCADE,
	server_id text NOT NULL,
	node_id text NOT NULL DEFAULT '',
	protocol_name text NOT NULL,
	uuid text NOT NULL,
	remote_addr text NOT NULL DEFAULT '',
	connected_at timestamptz NOT NULL DEFAULT now(),
	last_seen_at timestamptz NOT NULL DEFAULT now(),
	ended_at timestamptz,
	end_reason text
);

CREATE INDEX IF NOT EXISTS player_presences_passport_active_idx ON player_presences (passport_id) WHERE ended_at IS NULL;
CREATE INDEX IF NOT EXISTS player_presences_profile_active_idx ON player_presences (profile_id) WHERE ended_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS player_presences_profile_server_active_unique
	ON player_presences (profile_id, server_id)
	WHERE ended_at IS NULL;

CREATE TABLE IF NOT EXISTS node_actions (
	id text PRIMARY KEY,
	node_id text NOT NULL REFERENCES velocity_nodes(id) ON DELETE CASCADE,
	action_type text NOT NULL CHECK (action_type IN ('disconnect', 'presence_check')),
	presence_id text NOT NULL DEFAULT '',
	passport_id text NOT NULL DEFAULT '',
	profile_id text NOT NULL DEFAULT '',
	uuid text NOT NULL DEFAULT '',
	protocol_name text NOT NULL DEFAULT '',
	reason text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz,
	acked_at timestamptz
);

ALTER TABLE node_actions DROP CONSTRAINT IF EXISTS node_actions_action_type_check;
ALTER TABLE node_actions ADD CONSTRAINT node_actions_action_type_check CHECK (action_type IN ('disconnect', 'presence_check'));

CREATE INDEX IF NOT EXISTS node_actions_pending_idx
	ON node_actions (node_id, created_at)
	WHERE acked_at IS NULL;
CREATE INDEX IF NOT EXISTS node_actions_presence_idx ON node_actions (presence_id);
CREATE INDEX IF NOT EXISTS node_actions_profile_idx ON node_actions (profile_id);

CREATE TABLE IF NOT EXISTS player_bans (
	id text PRIMARY KEY,
	scope text NOT NULL CHECK (scope IN ('passport', 'profile')),
	target_id text NOT NULL,
	reason text NOT NULL,
	created_by text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz,
	revoked_by text,
	revoked_at timestamptz,
	revoke_reason text
);

CREATE INDEX IF NOT EXISTS player_bans_target_active_idx
	ON player_bans (scope, target_id)
	WHERE revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS downstream_servers (
	id text PRIMARY KEY,
	slug text NOT NULL UNIQUE,
	display_name text NOT NULL,
	status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'hidden', 'disabled')),
	registration_open boolean NOT NULL DEFAULT true,
	portal_theme jsonb NOT NULL DEFAULT '{}'::jsonb,
	portal_config jsonb NOT NULL DEFAULT '{}'::jsonb,
	extension_providers text[] NOT NULL DEFAULT ARRAY[]::text[],
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS downstream_server_status (
	server_id text PRIMARY KEY REFERENCES downstream_servers(id) ON DELETE CASCADE,
	node_id text NOT NULL DEFAULT '',
	online_players integer NOT NULL DEFAULT 0 CHECK (online_players >= 0),
	max_players integer NOT NULL DEFAULT 0 CHECK (max_players >= 0),
	source text NOT NULL DEFAULT 'heartbeat',
	reported_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS downstream_server_status_reported_at_idx
	ON downstream_server_status (reported_at DESC);

UPDATE downstream_servers
SET portal_config = jsonb_set(COALESCE(portal_config, '{}'::jsonb), '{player_messages}', (
	SELECT value FROM system_settings WHERE key = 'player_messages'
), true)
WHERE NOT (COALESCE(portal_config, '{}'::jsonb) ? 'player_messages')
	AND EXISTS (SELECT 1 FROM system_settings WHERE key = 'player_messages');

CREATE TABLE IF NOT EXISTS downstream_server_privileged_passports (
	server_id text NOT NULL REFERENCES downstream_servers(id) ON DELETE CASCADE,
	passport_id text NOT NULL REFERENCES passports(uuid) ON DELETE CASCADE,
	privileges text[] NOT NULL DEFAULT ARRAY['maintenance_join']::text[],
	created_by text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (server_id, passport_id)
);

ALTER TABLE downstream_server_privileged_passports ADD COLUMN IF NOT EXISTS privileges text[] NOT NULL DEFAULT ARRAY['maintenance_join']::text[];

CREATE INDEX IF NOT EXISTS downstream_server_privileged_passports_passport_idx
	ON downstream_server_privileged_passports (passport_id);

CREATE TABLE IF NOT EXISTS transfer_grants (
	id text PRIMARY KEY,
	player_id text NOT NULL REFERENCES profiles(uuid) ON DELETE CASCADE,
	passport_id text REFERENCES passports(uuid) ON DELETE CASCADE,
	server_id text NOT NULL REFERENCES downstream_servers(id) ON DELETE CASCADE,
	portal_node_id text NOT NULL DEFAULT '',
	portal_source text NOT NULL DEFAULT '',
	remote_ip text NOT NULL DEFAULT '',
	gate_node_id text NOT NULL DEFAULT '',
	token_hash text NOT NULL UNIQUE,
	uuid text NOT NULL,
	protocol_name text NOT NULL,
	target_host text NOT NULL,
	target_port integer NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL,
	consumed_at timestamptz
);

CREATE INDEX IF NOT EXISTS transfer_grants_token_hash_idx ON transfer_grants (token_hash);
CREATE INDEX IF NOT EXISTS transfer_grants_expires_at_idx ON transfer_grants (expires_at);
CREATE INDEX IF NOT EXISTS transfer_grants_server_player_idx ON transfer_grants (server_id, player_id);
ALTER TABLE transfer_grants ADD COLUMN IF NOT EXISTS portal_source text NOT NULL DEFAULT '';
ALTER TABLE transfer_grants ADD COLUMN IF NOT EXISTS remote_ip text NOT NULL DEFAULT '';
ALTER TABLE transfer_grants ADD COLUMN IF NOT EXISTS passport_id text REFERENCES passports(uuid) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS transfer_grants_passport_idx ON transfer_grants (passport_id);

CREATE TABLE IF NOT EXISTS extension_player_data (
	id text PRIMARY KEY,
	server_id text NOT NULL,
	player_id text NOT NULL REFERENCES profiles(uuid) ON DELETE CASCADE,
	provider text NOT NULL,
	schema_json jsonb NOT NULL,
	data_json jsonb NOT NULL,
	visibility text NOT NULL DEFAULT 'player_visible' CHECK (visibility IN ('private', 'player_visible', 'public')),
	source text NOT NULL DEFAULT 'node_api',
	created_at timestamptz NOT NULL DEFAULT now(),
	updated_at timestamptz NOT NULL DEFAULT now(),
	UNIQUE (server_id, player_id, provider)
);

CREATE INDEX IF NOT EXISTS extension_player_data_player_idx ON extension_player_data (player_id);
`
