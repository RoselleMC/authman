import { Suspense, lazy, useMemo } from "react";
import { useNavigate } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import {
  Badge,
  Button,
  Card,
  EmptyState,
  ErrorState,
  HealthBanner,
  Icon,
  PageHeader,
  PageShell,
  Skeleton,
  StatCard,
  StatGrid,
  cx,
  formatRelativeTime,
  useI18n,
  type HealthTone,
} from "@authman/shared";
import { fetchOverview } from "../api/admin";
import { OverviewTabs } from "./overview/OverviewTabs";
import { useLiveOverviewMap } from "./overview/useLiveOverviewMap";

const WorldMap = lazy(() => import("./overview/WorldMap"));

function formatBytes(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  const index = Math.min(Math.floor(Math.log(value) / Math.log(1024)), units.length - 1);
  return `${(value / 1024 ** index).toFixed(index === 0 ? 0 : 1)} ${units[index]}`;
}

export function OverviewPage() {
  const { t } = useI18n();
  const navigate = useNavigate();

  const overviewQ = useQuery({
    queryKey: ["admin.overview"],
    queryFn: fetchOverview,
    refetchInterval: 30_000,
    refetchIntervalInBackground: false,
  });
  const { map, query: mapQ } = useLiveOverviewMap();
  const s = map.summary;
  const overview = overviewQ.data;

  const mojangState = overview?.mojang_status ?? "empty";
  const mojangTone: HealthTone =
    mojangState === "healthy" ? "success" : mojangState === "partial" ? "warning" : mojangState === "critical" ? "danger" : "neutral";

  // A single, honest attention banner — only when something is actionable.
  const attention = useMemo(() => {
    const items: string[] = [];
    if (s.activity.failures > 0) items.push(t("admin.overview.attention.failures").replace("{count}", String(s.activity.failures)));
    if (s.nodes.stale > 0) items.push(t("admin.overview.attention.staleNodes").replace("{count}", String(s.nodes.stale)));
    if (s.cdn.total > 0 && s.cdn.ready < s.cdn.total) items.push(t("admin.overview.attention.cdn").replace("{count}", String(s.cdn.total - s.cdn.ready)));
    if (s.geo_sources.error > 0) items.push(t("admin.overview.attention.geo").replace("{count}", String(s.geo_sources.error)));
    return items;
  }, [s, t]);

  const unlocatedTotal = s.unlocated.nodes + s.unlocated.players + s.unlocated.activity;

  return (
    <PageShell testId="overview-page" className="overview-page">
      <PageHeader
        title={t("admin.overview.heading")}
        desc={t("admin.overview.desc")}
        action={
          map.generated_at ? (
            <span className="overview-asof">
              <Icon name="clock" size={13} /> {t("admin.overview.asof").replace("{time}", formatRelativeTime(map.generated_at))}
            </span>
          ) : undefined
        }
      />
      <OverviewTabs value="summary" />

      {overviewQ.error && mapQ.error ? <ErrorState error={mapQ.error} onRetry={() => mapQ.refetch()} /> : null}

      {attention.length > 0 ? (
        <HealthBanner tone="warning" title={t("admin.overview.attention.title")} desc={attention.join(" · ")} />
      ) : null}

      <div className="overview-primary" role="tabpanel" aria-label={t("admin.overview.tab.summary")}>
        <div className="overview-kpi-rail">
          <StatGrid>
            <StatCard icon="users" label={t("admin.overview.kpi.online")} value={s.players_online} tone={s.players_online > 0 ? "success" : "neutral"} loading={mapQ.isLoading} />
            <StatCard
              icon="server"
              label={t("admin.overview.kpi.nodes")}
              value={<Fraction now={s.nodes.online} total={s.nodes.total} />}
              tone={s.nodes.stale > 0 ? "warning" : "neutral"}
              loading={mapQ.isLoading}
            />
            <StatCard
              icon="globe"
              label={t("admin.overview.kpi.cdn")}
              value={<Fraction now={s.cdn.ready} total={s.cdn.total} />}
              tone={s.cdn.total > 0 && s.cdn.ready < s.cdn.total ? "warning" : "neutral"}
              loading={mapQ.isLoading}
            />
            <StatCard icon="arrowRight" label={t("admin.overview.kpi.logins")} value={s.activity.logins} sub={t("admin.overview.window")} loading={mapQ.isLoading} />
            <StatCard icon="layers" label={t("admin.overview.kpi.transfers")} value={s.activity.transfers} sub={t("admin.overview.window")} loading={mapQ.isLoading} />
            <StatCard
              icon="alert"
              label={t("admin.overview.kpi.failures")}
              value={s.activity.failures}
              sub={t("admin.overview.window")}
              tone={s.activity.failures > 0 ? "danger" : "neutral"}
              loading={mapQ.isLoading}
            />
          </StatGrid>
        </div>

        <Card
          testId="overview-map-card"
          className="overview-map-card"
          title={t("admin.overview.map.title")}
          actions={
            unlocatedTotal > 0 ? (
              <Badge tone="neutral">{t("admin.overview.map.unlocated").replace("{count}", String(unlocatedTotal))}</Badge>
            ) : null
          }
          noBody
        >
          <Suspense fallback={<div className="overview-map__fallback"><Skeleton height={420} radius={8} /></div>}>
            <WorldMap
              entities={map.entities}
              flows={map.flows}
              loading={mapQ.isLoading}
              error={mapQ.error && !mapQ.data ? mapQ.error : undefined}
              onRetry={() => mapQ.refetch()}
              unlocated={s.unlocated}
            />
          </Suspense>
        </Card>
      </div>

      <div className="overview-panels">
        <Card testId="overview-infra" title={t("admin.overview.infra.title")} noBody>
          <div className="overview-rows">
            <OverviewRow
              icon="layers"
              label={t("admin.overview.infra.portals")}
              value={<Fraction now={s.portals.online} total={s.portals.total} />}
              tone={s.portals.total > 0 && s.portals.online < s.portals.total ? "warning" : "neutral"}
              onClick={() => navigate("/login-portals")}
            />
            <OverviewRow
              icon="server"
              label={t("admin.overview.infra.downstreams")}
              value={<Fraction now={s.downstreams.online} total={s.downstreams.total} />}
              tone={s.downstreams.total > 0 && s.downstreams.online < s.downstreams.total ? "warning" : "neutral"}
              onClick={() => navigate("/nodes")}
            />
            <OverviewRow
              icon="globe"
              label={t("admin.overview.infra.cdn")}
              value={<Fraction now={s.cdn.ready} total={s.cdn.total} />}
              tone={s.cdn.total > 0 && s.cdn.ready < s.cdn.total ? "warning" : "neutral"}
              onClick={() => navigate("/cdn")}
            />
            <OverviewRow
              icon="activity"
              label={t("admin.overview.infra.mojang")}
              value={<Badge tone={mojangTone} dot>{t(`admin.overview.health.${mojangState}`, mojangState)}</Badge>}
              onClick={() => navigate("/settings/mojang")}
            />
          </div>
        </Card>

        <Card testId="overview-delivery" title={t("admin.overview.delivery.title")} noBody>
          <div className="overview-rows">
            <OverviewRow icon="download" label={t("admin.overview.delivery.transfers")} value={String(s.cdn.active_transfers)} onClick={() => navigate("/cdn")} />
            <OverviewRow icon="activity" label={t("admin.overview.delivery.egress")} value={`${formatBytes(s.cdn.egress_bytes_per_second)}/s`} onClick={() => navigate("/cdn")} />
            <OverviewRow
              icon="database"
              label={t("admin.overview.delivery.geo")}
              value={<Fraction now={s.geo_sources.ready} total={s.geo_sources.total} />}
              tone={s.geo_sources.error > 0 ? "danger" : "neutral"}
              onClick={() => navigate("/settings/geo")}
            />
            <OverviewRow
              icon="user"
              label={t("admin.overview.delivery.identities")}
              value={overview ? String(overview.total_players) : "—"}
              sub={overview ? t("admin.overview.delivery.identitiesSub").replace("{premium}", String(overview.premium_players)).replace("{offline}", String(overview.offline_players)) : undefined}
              onClick={() => navigate("/profiles")}
            />
          </div>
        </Card>

        <Card
          testId="overview-audit-card"
          className="overview-audit-card"
          title={t("admin.overview.audit")}
          actions={
            <Button variant="ghost" size="sm" onClick={() => navigate("/audit")} data-testid="overview-audit-viewAll">
              {t("admin.overview.viewAll")}
            </Button>
          }
          noBody
        >
          {overviewQ.isLoading ? (
            <div style={{ padding: 16 }}>
              <Skeleton height={16} />
              <div style={{ height: 8 }} />
              <Skeleton height={16} />
            </div>
          ) : !overview || overview.audit_events.length === 0 ? (
            <EmptyState icon="list" title={t("common.empty")} testId="overview-audit-empty" />
          ) : (
            <div className="overview-audit-scroll">
              <ul className="mini-audit">
                {overview.audit_events.slice(0, 6).map((ev) => (
                  <li key={ev.id || `${ev.event_type}-${ev.created_at}`} className="mini-audit-item" data-testid={`overview-audit-${ev.id || ev.event_type}`}>
                    <span className={cx("actor-tag", `actor-tag--${ev.actor_type}`)}>{t(`admin.audit.actor.${ev.actor_type}`, ev.actor_type)}</span>
                    <span className="mini-audit-event">
                      <span>{t(`audit.event.${ev.event_type}`, ev.event_type)}</span>
                      <code className="mono event-type">{ev.event_type}</code>
                    </span>
                    <span className="mini-audit-target" title={ev.target_label}>{ev.target_label}</span>
                    <span className="mini-audit-time">{formatRelativeTime(ev.created_at)}</span>
                  </li>
                ))}
              </ul>
            </div>
          )}
        </Card>
      </div>
    </PageShell>
  );
}

function Fraction({ now, total }: { now: number; total: number }) {
  return (
    <span className="overview-fraction">
      {now}
      <small>/{total}</small>
    </span>
  );
}

interface OverviewRowProps {
  icon: string;
  label: string;
  value: React.ReactNode;
  sub?: string;
  tone?: "neutral" | "warning" | "danger";
  onClick?: () => void;
}

function OverviewRow({ icon, label, value, sub, tone = "neutral", onClick }: OverviewRowProps) {
  return (
    <button type="button" className={cx("overview-row", tone !== "neutral" && `overview-row--${tone}`)} onClick={onClick}>
      <span className="overview-row__icon"><Icon name={icon} size={16} /></span>
      <span className="overview-row__label">
        <span className="overview-row__label-main">{label}</span>
        {sub ? <small>{sub}</small> : null}
      </span>
      <span className="overview-row__value">{value}</span>
      <Icon name="chevronRight" size={15} />
    </button>
  );
}
