import { useEffect } from "react";
import { useQuery } from "@tanstack/react-query";
import { fetchOverviewMap, overviewMapEventsURL, type OverviewMap } from "../../api/admin";

export const EMPTY_OVERVIEW_MAP: OverviewMap = {
  generated_at: "",
  window_seconds: 1800,
  activity_ttl_seconds: 45,
  summary: {
    players_online: 0,
    players_shown: 0,
    nodes: { total: 0, online: 0, stale: 0 },
    portals: { total: 0, online: 0 },
    downstreams: { total: 0, online: 0 },
    cdn: { total: 0, ready: 0, active_transfers: 0, egress_bytes_per_second: 0 },
    activity: { logins: 0, transfers: 0, failures: 0 },
    geo_sources: { total: 0, ready: 0, error: 0 },
    located: 0,
    unlocated: { nodes: 0, players: 0, activity: 0 },
  },
  entities: [],
  flows: [],
  unlocated_activities: [],
};

export function useLiveOverviewMap() {
  const query = useQuery({
    queryKey: ["admin.overview.map"],
    queryFn: fetchOverviewMap,
    refetchInterval: 10_000,
    refetchIntervalInBackground: false,
  });
  const refetch = query.refetch;

  useEffect(() => {
    if (typeof EventSource === "undefined") return undefined;
    const stream = new EventSource(overviewMapEventsURL(), { withCredentials: true });
    let refreshTimer: number | undefined;
    const refresh = () => {
      if (refreshTimer !== undefined) return;
      refreshTimer = window.setTimeout(() => {
        refreshTimer = undefined;
        void refetch();
      }, 120);
    };
    stream.addEventListener("audit", refresh);
    return () => {
      if (refreshTimer !== undefined) window.clearTimeout(refreshTimer);
      stream.removeEventListener("audit", refresh);
      stream.close();
    };
  }, [refetch]);

  return { map: query.data ?? EMPTY_OVERVIEW_MAP, query };
}
