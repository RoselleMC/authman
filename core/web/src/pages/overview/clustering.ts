import type { OverviewMapEntity, OverviewMapEntityStatus, OverviewMapEntityType } from "../../api/admin";

export type MapEntityTone = "success" | "failure" | "neutral" | "warning";

export interface ProjectedEntity {
  entity: OverviewMapEntity;
  x: number;
  y: number;
  priority: number;
}

export interface MapCluster {
  id: string;
  x: number;
  y: number;
  leader: ProjectedEntity;
  members: ProjectedEntity[];
  counts: Record<OverviewMapEntityType, number>;
  worst: OverviewMapEntityStatus;
  tone: MapEntityTone;
  spreadFrom?: { x: number; y: number };
}

export interface MapAnchor {
  x: number;
  y: number;
}

const STATUS_RANK: Record<OverviewMapEntityStatus, number> = {
  degraded: 3,
  offline: 2,
  stale: 1,
  recent: 0,
  online: 0,
};

const TONE_RANK: Record<MapEntityTone, number> = {
  success: 0,
  neutral: 1,
  warning: 2,
  failure: 3,
};

export function entityTone(entity: OverviewMapEntity): MapEntityTone {
  if (entity.outcome === "failure") return "failure";
  if (entity.outcome === "neutral") return "neutral";
  if (entity.outcome === "success") return "success";
  if (entity.status === "degraded" || entity.status === "offline") return "failure";
  if (entity.status === "stale") return "warning";
  return "success";
}

// Operational infrastructure and anything failing must survive crowding ahead of
// idle players, so priority drives both which item leads a cluster and the order
// clusters seed. Higher wins.
export function entityPriority(entity: OverviewMapEntity): number {
  let priority = 0;
  if (entity.type !== "player") priority += 100;
  if (entity.outcome === "failure" || entity.status === "degraded") priority += 1000;
  else if (entity.status === "stale") priority += 40;
  else if (entity.outcome === "neutral") priority += 30;
  else if (entity.status === "recent") priority += 25;
  priority += entity.type === "core" ? 10 : entity.type === "portal" ? 9 : entity.type === "downstream" ? 8 : entity.type === "cdn" ? 7 : entity.type === "other" ? 3 : 1;
  return priority;
}

function emptyCounts(): Record<OverviewMapEntityType, number> {
  return { core: 0, portal: 0, downstream: 0, cdn: 0, player: 0, other: 0 };
}

/**
 * Greedy priority clustering in base-projection space. `thresholdBase` is the
 * merge radius already divided by the current zoom scale, so the visual merge
 * distance stays constant on screen as the operator zooms. Higher-priority
 * points seed clusters first, keeping infrastructure and failures distinct.
 */
export function clusterEntities(points: ProjectedEntity[], thresholdBase: number): MapCluster[] {
  const ordered = [...points].sort((a, b) => b.priority - a.priority);
  const clusters: MapCluster[] = [];
  const threshold2 = thresholdBase * thresholdBase;

  for (const point of ordered) {
    let target: MapCluster | null = null;
    let best = threshold2;
    for (const cluster of clusters) {
      const dx = cluster.x - point.x;
      const dy = cluster.y - point.y;
      const dist2 = dx * dx + dy * dy;
      if (dist2 <= best) {
        best = dist2;
        target = cluster;
      }
    }
    if (target) {
      const memberCount = target.members.length;
      target.x = (target.x * memberCount + point.x) / (memberCount + 1);
      target.y = (target.y * memberCount + point.y) / (memberCount + 1);
      target.members.push(point);
      target.counts[point.entity.type] += 1;
      if (STATUS_RANK[point.entity.status] > STATUS_RANK[target.worst]) target.worst = point.entity.status;
      const tone = entityTone(point.entity);
      if (TONE_RANK[tone] > TONE_RANK[target.tone]) target.tone = tone;
      continue;
    }
    const counts = emptyCounts();
    counts[point.entity.type] += 1;
    clusters.push({
      id: point.entity.id,
      x: point.x,
      y: point.y,
      leader: point,
      members: [point],
      counts,
      worst: point.entity.status,
      tone: entityTone(point.entity),
    });
  }
  return clusters;
}

/**
 * Expands crowded clusters into deterministic singleton markers at maximum
 * zoom. Offsets are expressed in screen pixels and converted back into base
 * projection units, so the spread remains legible without moving the reported
 * geographic anchor.
 */
export function spreadClusters(clusters: MapCluster[], scale: number): MapCluster[] {
  const safeScale = Math.max(1, scale);
  const expanded: MapCluster[] = [];
  for (const cluster of clusters) {
    if (cluster.members.length <= 1) {
      expanded.push(cluster);
      continue;
    }
    const members = [...cluster.members].sort((left, right) =>
      right.priority - left.priority || left.entity.id.localeCompare(right.entity.id),
    );
    let cursor = 0;
    let ring = 0;
    while (cursor < members.length) {
      const ringSize = Math.min(members.length - cursor, 8 + ring * 4);
      const radius = (16 + ring * 14) / safeScale;
      for (let index = 0; index < ringSize; index += 1) {
        const member = members[cursor + index]!;
        const angle = -Math.PI / 2 + (Math.PI * 2 * index) / ringSize;
        const counts = emptyCounts();
        counts[member.entity.type] = 1;
        expanded.push({
          id: member.entity.id,
          x: cluster.x + Math.cos(angle) * radius,
          y: cluster.y + Math.sin(angle) * radius,
          leader: member,
          members: [member],
          counts,
          worst: member.entity.status,
          tone: entityTone(member.entity),
          spreadFrom: { x: cluster.x, y: cluster.y },
        });
      }
      cursor += ringSize;
      ring += 1;
    }
  }
  return expanded;
}

/**
 * Resolves every entity to the marker currently representing it. While points
 * are clustered they all share the cluster anchor; once expanded each entity
 * receives its own rendered marker position.
 */
export function clusterEntityAnchors(clusters: MapCluster[]): Map<string, MapAnchor> {
  const anchors = new Map<string, MapAnchor>();
  for (const cluster of clusters) {
    const anchor = { x: cluster.x, y: cluster.y };
    for (const member of cluster.members) anchors.set(member.entity.id, anchor);
  }
  return anchors;
}

export function sameEntityAnchors(left: Map<string, MapAnchor>, right: Map<string, MapAnchor>): boolean {
  if (left.size !== right.size) return false;
  for (const [id, anchor] of left) {
    const candidate = right.get(id);
    if (!candidate || candidate.x !== anchor.x || candidate.y !== anchor.y) return false;
  }
  return true;
}
