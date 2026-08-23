import { Suspense, lazy } from "react";
import { Badge, Card, Icon, PageHeader, PageShell, Skeleton, formatRelativeTime, useI18n } from "@authman/shared";
import { OverviewTabs } from "./overview/OverviewTabs";
import { useLiveOverviewMap } from "./overview/useLiveOverviewMap";

const WorldMap = lazy(() => import("./overview/WorldMap"));

export function OverviewMapPage() {
  const { t } = useI18n();
  const { map, query: mapQ } = useLiveOverviewMap();
  const unlocatedTotal = map.summary.unlocated.nodes + map.summary.unlocated.players + map.summary.unlocated.activity;

  return (
    <PageShell testId="overview-map-page" className="overview-map-page">
      <PageHeader
        title={t("admin.overview.heading")}
        desc={t("admin.overview.desc")}
        action={map.generated_at ? (
          <span className="overview-asof">
            <Icon name="clock" size={13} /> {t("admin.overview.asof").replace("{time}", formatRelativeTime(map.generated_at))}
          </span>
        ) : undefined}
      />
      <OverviewTabs value="map" />
      <div className="overview-map-page__content" role="tabpanel" aria-label={t("admin.overview.tab.map")}>
        <Card
          testId="overview-full-map-card"
          className="overview-map-card overview-map-card--full"
          title={t("admin.overview.map.title")}
          actions={unlocatedTotal > 0 ? (
            <Badge tone="neutral">{t("admin.overview.map.unlocated").replace("{count}", String(unlocatedTotal))}</Badge>
          ) : null}
          noBody
        >
          <Suspense fallback={<div className="overview-map__fallback"><Skeleton height="100%" radius={8} /></div>}>
            <WorldMap
              entities={map.entities}
              flows={map.flows}
              loading={mapQ.isLoading}
              error={mapQ.error && !mapQ.data ? mapQ.error : undefined}
              onRetry={() => mapQ.refetch()}
              unlocated={map.summary.unlocated}
              wheelZoomMode="direct"
            />
          </Suspense>
        </Card>
      </div>
    </PageShell>
  );
}
