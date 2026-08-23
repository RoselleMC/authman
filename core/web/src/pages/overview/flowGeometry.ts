export interface FlowRouteSeed {
  id: string;
  timestampMs: number;
  x1: number;
  y1: number;
  x2: number;
  y2: number;
}

export interface FlowCurve {
  d: string;
  end: { x: number; y: number; angle: number };
  length: number;
}

export type FlowLaneRegistry = Map<string, Map<string, number>>;

const MAX_DISPLAY_LANE = 5;
const LOCAL_ROUTE_DISTANCE = 0.5;

function anchorKey(x: number, y: number): string {
  return `${x.toFixed(3)},${y.toFixed(3)}`;
}

function routeKey(route: FlowRouteSeed): string {
  return `${anchorKey(route.x1, route.y1)}>${anchorKey(route.x2, route.y2)}`;
}

function balancedLane(index: number): number {
  if (index === 0) return 0;
  const magnitude = Math.ceil(index / 2);
  return index % 2 === 1 ? magnitude : -magnitude;
}

/**
 * Keeps a route on the same curvature lane while it remains visible. Grouping
 * uses rendered anchors, so entities hidden inside the same aggregate marker
 * fan out exactly as the operator sees them rather than by their raw location.
 */
export function assignFlowLanes(routes: FlowRouteSeed[], registry: FlowLaneRegistry): Map<string, number> {
  const groups = new Map<string, FlowRouteSeed[]>();
  for (const route of routes) {
    const key = routeKey(route);
    const group = groups.get(key);
    if (group) group.push(route);
    else groups.set(key, [route]);
  }

  for (const key of [...registry.keys()]) {
    if (!groups.has(key)) registry.delete(key);
  }

  const result = new Map<string, number>();
  for (const [key, group] of groups) {
    let lanes = registry.get(key);
    if (!lanes) {
      lanes = new Map<string, number>();
      registry.set(key, lanes);
    }

    const activeIDs = new Set(group.map((route) => route.id));
    for (const id of [...lanes.keys()]) {
      if (!activeIDs.has(id)) lanes.delete(id);
    }

    if (group.length === 1) {
      lanes.clear();
      lanes.set(group[0]!.id, 0);
      result.set(group[0]!.id, 0);
      continue;
    }

    const occupied = new Set(lanes.values());
    const ordered = [...group].sort((left, right) => left.timestampMs - right.timestampMs || left.id.localeCompare(right.id));
    for (const route of ordered) {
      if (lanes.has(route.id)) continue;
      let candidateIndex = 0;
      let candidate = balancedLane(candidateIndex);
      while (occupied.has(candidate)) {
        candidateIndex += 1;
        candidate = balancedLane(candidateIndex);
      }
      lanes.set(route.id, candidate);
      occupied.add(candidate);
    }

    const maxMagnitude = Math.max(1, ...[...lanes.values()].map((lane) => Math.abs(lane)));
    const compression = maxMagnitude > MAX_DISPLAY_LANE ? MAX_DISPLAY_LANE / maxMagnitude : 1;
    for (const route of group) result.set(route.id, (lanes.get(route.id) ?? 0) * compression);
  }
  return result;
}

function sampledCurveLength(pointAt: (t: number) => [number, number], segments = 12): number {
  let [previousX, previousY] = pointAt(0);
  let length = 0;
  for (let index = 1; index <= segments; index += 1) {
    const [x, y] = pointAt(index / segments);
    length += Math.hypot(x - previousX, y - previousY);
    previousX = x;
    previousY = y;
  }
  return Math.max(1, length);
}

export function isLocalFlowRoute(route: FlowRouteSeed): boolean {
  return Math.hypot(route.x2 - route.x1, route.y2 - route.y1) < LOCAL_ROUTE_DISTANCE;
}

export function buildFlowCurve(route: FlowRouteSeed, lane: number): FlowCurve | null {
  const { x1, y1, x2, y2 } = route;
  const dx = x2 - x1;
  const dy = y2 - y1;
  const norm = Math.hypot(dx, dy);

  if (isLocalFlowRoute(route)) return null;

  const baseOffset = Math.min(70, Math.max(4, norm * 0.18));
  const laneSpacing = Math.min(18, Math.max(8, norm * 0.055));
  const offset = baseOffset + lane * laneSpacing;
  const cx = (x1 + x2) / 2 + (dy / norm) * offset;
  const cy = (y1 + y2) / 2 - (dx / norm) * offset;
  const d = `M${x1},${y1} Q${cx},${cy} ${x2},${y2}`;
  const angle = (Math.atan2(y2 - cy, x2 - cx) * 180) / Math.PI;
  const length = sampledCurveLength((t) => {
    const u = 1 - t;
    return [
      u * u * x1 + 2 * u * t * cx + t * t * x2,
      u * u * y1 + 2 * u * t * cy + t * t * y2,
    ];
  });
  return { d, end: { x: x2, y: y2, angle }, length };
}
