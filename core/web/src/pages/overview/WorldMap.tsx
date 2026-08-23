import { memo, useCallback, useEffect, useMemo, useRef, useState, type CSSProperties } from "react";
import { EmptyState, ErrorState, Icon, Skeleton, useI18n } from "@authman/shared";
import type {
  OverviewMapEntity,
  OverviewMapEntityStatus,
  OverviewMapEntityType,
  OverviewMapFlow,
} from "../../api/admin";
import { ADMIN1_LOAD_SCALE, getAdmin1Paths, type Admin1Path } from "./admin1Geography";
import { MAP_HEIGHT, MAP_WIDTH, getWorldGeography, type MapProjectionMode } from "./worldGeography";
import { clusterEntities, clusterEntityAnchors, entityPriority, entityTone, sameEntityAnchors, spreadClusters, type MapCluster, type ProjectedEntity } from "./clustering";
import { assignFlowLanes, buildFlowCurve, isLocalFlowRoute, type FlowLaneRegistry, type FlowRouteSeed } from "./flowGeometry";

interface WorldMapProps {
  entities: OverviewMapEntity[];
  flows: OverviewMapFlow[];
  loading?: boolean;
  error?: unknown;
  onRetry?: () => void;
  unlocated?: { nodes: number; players: number; activity: number };
  wheelZoomMode?: "modifier" | "direct";
}

const MIN_SCALE = 1;
const MAX_SCALE = 24;
const MERGE_PX = 34; // on-screen merge radius for clustering
const RECENT_MS = 2 * 60 * 1000;
const FLOW_WINDOW_MS = 30 * 60 * 1000;
const ACTIVITY_EXIT_MS = 5_000;
const FLOW_ENTER_MS = 1_400;
const MAX_ANIMATED_FLOWS = 96;
const MAX_LIFECYCLE_FLOWS_PER_PHASE = 48;
const MAX_MOVING_FLOWS_PER_OUTCOME = 24;
const FLOW_OPACITY_BUCKET = 0.05;
const ENTITY_TYPES: OverviewMapEntityType[] = ["core", "portal", "downstream", "cdn", "player", "other"];
const HOVER_CARD_WIDTH = 248;
const HOVER_CARD_HEIGHT = 214;
const HOVER_CARD_GAP = 12;
const HOVER_CARD_MARGIN = 8;
const PROJECTION_STORAGE_KEY = "authman.overview.mapProjection";
const VIEW_SPRING_STIFFNESS = 120;
const VIEW_SPRING_DAMPING = 16;
const PAN_INERTIA_FRICTION = 5.5;
const PAN_INERTIA_MIN_SPEED = 35;
const PAN_INERTIA_STOP_SPEED = 18;
const PAN_INERTIA_MAX_SPEED = 2800;
const PAN_VELOCITY_RESPONSE_SECONDS = 0.025;

function springStep(value: number, target: number, velocity: number, deltaSeconds: number): [number, number] {
  const nextVelocity = velocity
    + ((target - value) * VIEW_SPRING_STIFFNESS - velocity * VIEW_SPRING_DAMPING) * deltaSeconds;
  return [value + nextVelocity * deltaSeconds, nextVelocity];
}

function initialProjectionMode(): MapProjectionMode {
  if (typeof window === "undefined") return "curved";
  try {
    return window.localStorage.getItem(PROJECTION_STORAGE_KEY) === "flat" ? "flat" : "curved";
  } catch {
    return "curved";
  }
}

interface View {
  scale: number;
  tx: number;
  ty: number;
}

interface DragState {
  startX: number;
  startY: number;
  lastX: number;
  lastY: number;
  lastAt: number;
  velocityX: number;
  velocityY: number;
  moved: boolean;
  pointerId: number;
  captured: boolean;
}

type ViewAnimationKind = "spring" | "inertia";

interface ProjectedFlow {
  flow: OverviewMapFlow;
  d: string;
  end: { x: number; y: number; angle: number };
  length: number;
  lane: number;
  timestampMs: number;
}

interface ProjectedLocalFlow {
  flow: OverviewMapFlow;
  x: number;
  y: number;
  timestampMs: number;
}

interface ProjectableFlowRoute extends FlowRouteSeed {
  flow: OverviewMapFlow;
  localAnchor?: { x: number; y: number };
}

interface LocalFlowPulse {
  key: string;
  x: number;
  y: number;
  radius: number;
  count: number;
  phase: OverviewMapFlow["phase"];
  outcome: OverviewMapFlow["outcome"];
  opacity: number;
  persistent: boolean;
  transient: boolean;
  entering: boolean;
  expiring: boolean;
}

interface LocalFlowGroup {
  key: string;
  anchorKey: string;
  x: number;
  y: number;
  count: number;
  phase: OverviewMapFlow["phase"];
  outcome: OverviewMapFlow["outcome"];
  latestTimestampMs: number;
  persistent: boolean;
  transient: boolean;
  latestExpiresAt: number | null;
}

interface HoverPlacement {
  below: boolean;
  style: CSSProperties & { "--map-tip-x": string };
}

function useReducedMotion(): boolean {
  const [reduced, setReduced] = useState(() =>
    typeof window !== "undefined" && !!window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches,
  );
  useEffect(() => {
    if (typeof window === "undefined" || !window.matchMedia) return undefined;
    const query = window.matchMedia("(prefers-reduced-motion: reduce)");
    const onChange = () => setReduced(query.matches);
    query.addEventListener?.("change", onChange);
    return () => query.removeEventListener?.("change", onChange);
  }, []);
  return reduced;
}

function clampView(view: View): View {
  const scale = Math.min(MAX_SCALE, Math.max(MIN_SCALE, view.scale));
  const minTx = MAP_WIDTH * (1 - scale);
  const minTy = MAP_HEIGHT * (1 - scale);
  return {
    scale,
    tx: Math.min(0, Math.max(minTx, view.tx)),
    ty: Math.min(0, Math.max(minTy, view.ty)),
  };
}

function expiresAt(value: string | null | undefined): number | null {
  if (!value) return null;
  const parsed = Date.parse(value);
  return Number.isFinite(parsed) ? parsed : null;
}

function isExpiring(value: string | null | undefined, now: number): boolean {
  const expires = expiresAt(value);
  return expires !== null && expires - now <= ACTIVITY_EXIT_MS;
}

function batchedFlowOpacity(opacity: number): number {
  return Math.max(0.12, Math.round(opacity / FLOW_OPACITY_BUCKET) * FLOW_OPACITY_BUCKET);
}

function flowActivityEntityID(flow: OverviewMapFlow): string {
  if (flow.from_entity_id) return flow.from_entity_id;
  return flow.id.startsWith("activity-") ? flow.id : `activity-${flow.id}`;
}

function markerShape(type: OverviewMapEntityType, x: number, y: number, r: number, key: string, extraClass: string, ariaHidden = true) {
  const props = { className: `map-marker__shape ${extraClass}`, "aria-hidden": ariaHidden } as const;
  switch (type) {
    case "player":
      return <circle key={key} cx={x} cy={y} r={r} {...props} />;
    case "downstream":
      return <rect key={key} x={x - r} y={y - r} width={r * 2} height={r * 2} rx={r * 0.35} {...props} />;
    case "cdn":
      return <polygon key={key} points={`${x},${y - r * 1.15} ${x + r},${y + r * 0.75} ${x - r},${y + r * 0.75}`} {...props} />;
    case "core":
      return <polygon key={key} points={`${x - r * 0.86},${y - r * 0.5} ${x},${y - r} ${x + r * 0.86},${y - r * 0.5} ${x + r * 0.86},${y + r * 0.5} ${x},${y + r} ${x - r * 0.86},${y + r * 0.5}`} {...props} />;
    case "other":
      return <polygon key={key} points={`${x},${y - r} ${x + r * 0.95},${y - r * 0.3} ${x + r * 0.58},${y + r * 0.82} ${x - r * 0.58},${y + r * 0.82} ${x - r * 0.95},${y - r * 0.3}`} {...props} />;
    case "portal":
    default:
      return <polygon key={key} points={`${x},${y - r} ${x + r},${y} ${x},${y + r} ${x - r},${y}`} {...props} />;
  }
}

const BaseGeographyLayer = memo(function BaseGeographyLayer({
  spherePath,
  countryPaths,
}: {
  spherePath: string;
  countryPaths: string[];
}) {
  return (
    <>
      <path d={spherePath} className="map-sphere" />
      {countryPaths.map((d, index) => <path key={index} d={d} className="map-country" />)}
    </>
  );
});

const LOCAL_OUTCOME_ORDER: Record<OverviewMapFlow["outcome"], number> = {
  success: 0,
  neutral: 1,
  failure: 2,
};

const LocalFlowPulses = memo(function LocalFlowPulses({
  flows,
  activityNow,
  reducedMotion,
  viewMoving,
}: {
  flows: ProjectedLocalFlow[];
  activityNow: number;
  reducedMotion: boolean;
  viewMoving: boolean;
}) {
  const pulses = useMemo<LocalFlowPulse[]>(() => {
    const grouped = new Map<string, LocalFlowGroup>();

    for (const projectedFlow of flows) {
      const { flow, x, y, timestampMs } = projectedFlow;
      const anchorKey = `${x.toFixed(3)},${y.toFixed(3)}`;
      const key = `${anchorKey}:${flow.outcome}`;
      const expires = expiresAt(flow.expires_at);
      const current = grouped.get(key);
      if (!current) {
        grouped.set(key, {
          key,
          anchorKey,
          x,
          y,
          count: 1,
          phase: flow.phase,
          outcome: flow.outcome,
          latestTimestampMs: timestampMs,
          persistent: !!flow.persistent,
          transient: !!flow.expires_at,
          latestExpiresAt: expires,
        });
        continue;
      }
      current.count += 1;
      current.persistent ||= !!flow.persistent;
      current.transient ||= !!flow.expires_at;
      if (expires !== null && (current.latestExpiresAt === null || expires > current.latestExpiresAt)) {
        current.latestExpiresAt = expires;
      }
      if (timestampMs >= current.latestTimestampMs) {
        current.latestTimestampMs = timestampMs;
        current.phase = flow.phase;
      }
    }

    const byAnchor = new Map<string, LocalFlowGroup[]>();
    for (const group of grouped.values()) {
      const anchor = byAnchor.get(group.anchorKey);
      if (anchor) anchor.push(group);
      else byAnchor.set(group.anchorKey, [group]);
    }

    const result: LocalFlowPulse[] = [];
    for (const anchorGroups of byAnchor.values()) {
      anchorGroups.sort((left, right) => LOCAL_OUTCOME_ORDER[left.outcome] - LOCAL_OUTCOME_ORDER[right.outcome]);
      anchorGroups.forEach((group, index) => {
        const ageMs = Math.max(0, activityNow - group.latestTimestampMs);
        const recent = ageMs <= RECENT_MS;
        const opacity = group.persistent
          ? 0.72
          : recent
            ? 0.92
            : Math.max(0.16, 0.72 * (1 - Math.min(1, ageMs / FLOW_WINDOW_MS)));
        result.push({
          key: group.key,
          x: group.x,
          y: group.y,
          radius: 10 + index * 5,
          count: group.count,
          phase: group.phase,
          outcome: group.outcome,
          opacity,
          persistent: group.persistent,
          transient: group.transient,
          entering: !reducedMotion && group.transient && ageMs <= FLOW_ENTER_MS,
          expiring: !group.persistent && group.latestExpiresAt !== null && group.latestExpiresAt - activityNow <= ACTIVITY_EXIT_MS,
        });
      });
    }
    return result;
  }, [activityNow, flows, reducedMotion]);

  return (
    <>
      {pulses.map((pulse) => (
        <g
          key={pulse.key}
          transform={`translate(${pulse.x} ${pulse.y})`}
          className={`map-local-activity map-local-activity--${pulse.phase} map-local-activity--${pulse.outcome}${pulse.persistent ? " map-local-activity--persistent" : ""}${pulse.transient ? " map-local-activity--transient" : ""}${pulse.entering ? " is-entering" : ""}${pulse.expiring ? " is-expiring" : ""}`}
          style={{ opacity: pulse.opacity }}
          aria-hidden="true"
          data-local-flow-count={pulse.count}
          data-local-flow-phase={pulse.phase}
          data-local-flow-outcome={pulse.outcome}
        >
          <g className="map-local-activity__glyph">
            <circle r={Math.max(6, pulse.radius - 3)} className="map-local-activity__glow" />
            <circle r={pulse.radius} className="map-local-activity__ring" />
            {!reducedMotion && !viewMoving ? (
              <>
                <circle r={pulse.radius} className="map-local-activity__wave" />
                <circle r={pulse.radius} className="map-local-activity__wave map-local-activity__wave--secondary" />
              </>
            ) : null}
          </g>
        </g>
      ))}
    </>
  );
});

const FlowPaths = memo(function FlowPaths({
  flows,
  activityNow,
  reducedMotion,
  viewMoving,
}: {
  flows: ProjectedFlow[];
  activityNow: number;
  reducedMotion: boolean;
  viewMoving: boolean;
}) {
  const lifecycleFlowIDs = useMemo(() => {
    if (reducedMotion) return new Set<string>();
    const entering: ProjectedFlow[] = [];
    const expiring: ProjectedFlow[] = [];
    for (const projectedFlow of flows) {
      if (!projectedFlow.flow.expires_at) continue;
      const ageMs = Math.max(0, activityNow - projectedFlow.timestampMs);
      if (isExpiring(projectedFlow.flow.expires_at, activityNow)) expiring.push(projectedFlow);
      else if (ageMs <= FLOW_ENTER_MS) entering.push(projectedFlow);
    }
    return new Set([
      ...expiring.slice(0, MAX_LIFECYCLE_FLOWS_PER_PHASE).map(({ flow }) => flow.id),
      ...entering.slice(-MAX_LIFECYCLE_FLOWS_PER_PHASE).map(({ flow }) => flow.id),
    ]);
  }, [activityNow, flows, reducedMotion]);

  if (viewMoving) {
    const movingGroups = new Map<string, ProjectedFlow[]>();
    for (const projectedFlow of flows) {
      const { flow } = projectedFlow;
      const group = movingGroups.get(flow.outcome);
      if (group) group.push(projectedFlow);
      else movingGroups.set(flow.outcome, [projectedFlow]);
    }
    const movingBatches = [...movingGroups.entries()].map(([outcome, group]) => {
      const rendered = group.length <= MAX_MOVING_FLOWS_PER_OUTCOME
        ? group
        : Array.from({ length: MAX_MOVING_FLOWS_PER_OUTCOME }, (_, index) => (
          group[Math.floor((index * group.length) / MAX_MOVING_FLOWS_PER_OUTCOME)]!
        ));
      return { outcome, count: group.length, paths: rendered.map(({ d }) => d) };
    });
    return (
      <>
        {movingBatches.map((batch) => (
          <g
            key={`moving-${batch.outcome}`}
            className={`map-flow map-flow--${batch.outcome} map-flow--moving`}
            style={{ opacity: 0.5 }}
            data-flow-count={batch.count}
            data-rendered-flow-count={batch.paths.length}
          >
            <path d={batch.paths.join(" ")} className="map-flow__line" />
          </g>
        ))}
      </>
    );
  }

  const batches = new Map<string, {
    key: string;
    paths: string[];
    phase: string;
    outcome: string;
    recent: boolean;
    transient: boolean;
    persistent: boolean;
    opacity: number;
  }>();
  const cometBatches = new Map<string, { key: string; paths: string[]; outcome: string; opacity: number }>();
  const lifecycleFlows: Array<ProjectedFlow & { entering: boolean; expiring: boolean; opacity: number }> = [];
  const endFlows: ProjectedFlow[] = [];

  for (const projectedFlow of flows) {
    const { flow, d, timestampMs } = projectedFlow;
    const ageMs = Math.max(0, activityNow - timestampMs);
    const recent = ageMs <= RECENT_MS;
    const transient = !!flow.expires_at;
    const persistent = !!flow.persistent;
    const lifecycle = lifecycleFlowIDs.has(flow.id);
    const expiring = lifecycle && isExpiring(flow.expires_at, activityNow);
    const entering = lifecycle && !expiring && ageMs <= FLOW_ENTER_MS;
    const rawOpacity = persistent ? 0.58 : recent ? 0.92 : Math.max(0.12, 0.7 * (1 - Math.min(1, ageMs / FLOW_WINDOW_MS)));

    if (entering || expiring) {
      lifecycleFlows.push({ ...projectedFlow, entering, expiring, opacity: rawOpacity });
      continue;
    }

    const opacity = batchedFlowOpacity(rawOpacity);
    const opacityKey = opacity.toFixed(2);
    const key = `${flow.phase}:${flow.outcome}:${recent}:${transient}:${persistent}:${opacityKey}`;
    const batch = batches.get(key);
    if (batch) batch.paths.push(d);
    else batches.set(key, {
      key,
      paths: [d],
      phase: flow.phase,
      outcome: flow.outcome,
      recent,
      transient,
      persistent,
      opacity,
    });
  }

  const animatedFlows = !reducedMotion && !viewMoving
    ? flows.filter(({ flow, timestampMs }) => flow.expires_at
      && flow.outcome !== "failure"
      && activityNow - timestampMs <= RECENT_MS
      && !lifecycleFlowIDs.has(flow.id))
      .slice(-MAX_ANIMATED_FLOWS)
    : [];
  for (const { flow, d, timestampMs } of animatedFlows) {
    const ageMs = Math.max(0, activityNow - timestampMs);
    const opacity = ageMs <= RECENT_MS ? 0.92 : Math.max(0.12, 0.7 * (1 - Math.min(1, ageMs / FLOW_WINDOW_MS)));
    const key = `${flow.outcome}:${opacity.toFixed(3)}`;
    const batch = cometBatches.get(key);
    if (batch) batch.paths.push(d);
    else cometBatches.set(key, { key, paths: [d], outcome: flow.outcome, opacity });
  }

  if (!viewMoving) {
    for (const projectedFlow of flows.slice(-MAX_ANIMATED_FLOWS)) {
      if (projectedFlow.flow.persistent || lifecycleFlowIDs.has(projectedFlow.flow.id)) continue;
      if (activityNow - projectedFlow.timestampMs <= RECENT_MS) endFlows.push(projectedFlow);
    }
  }

  return (
    <>
      {[...batches.values()].map((batch) => (
        <g
          key={`batch-${batch.key}`}
          className={`map-flow map-flow--${batch.phase} map-flow--${batch.outcome} ${batch.recent ? "map-flow--recent" : "map-flow--stale"}${batch.transient ? " map-flow--transient" : ""}${batch.persistent ? " map-flow--persistent" : ""}`}
          style={{ opacity: batch.opacity }}
          data-flow-count={batch.paths.length}
        >
          <path d={batch.paths.join(" ")} className="map-flow__line" />
        </g>
      ))}

      {[...cometBatches.values()].map((batch) => (
        <g key={`comet-${batch.key}`} className={`map-flow map-flow--${batch.outcome} map-flow--animated`} style={{ opacity: batch.opacity }}>
          <path d={batch.paths.join(" ")} className="map-flow__comet" />
        </g>
      ))}

      {lifecycleFlows.map(({ flow, d, length, lane, entering, expiring, opacity }) => (
        <g
          key={`lifecycle-${flow.id}`}
          className={`map-flow map-flow--${flow.phase} map-flow--${flow.outcome} map-flow--transient${entering ? " is-entering" : ""}${expiring ? " is-expiring" : ""}`}
          style={{
            opacity,
            "--map-flow-length": String(length),
            "--map-flow-negative-length": String(-length),
          } as CSSProperties}
          data-flow-id={flow.id}
          data-flow-lane={lane}
        >
          <path d={d} className="map-flow__draw" />
        </g>
      ))}

      {endFlows.map(({ flow, end }) => (
        <g key={`end-${flow.id}`} className={`map-flow map-flow--${flow.outcome}`}>
          <g transform={`translate(${end.x} ${end.y}) rotate(${end.angle})`} className="map-flow__end">
            <g className="map-flow__end-glyph">
              {flow.outcome === "failure" ? (
                <>
                  <line x1={-3.2} y1={-3.2} x2={3.2} y2={3.2} />
                  <line x1={-3.2} y1={3.2} x2={3.2} y2={-3.2} />
                </>
              ) : (
                <polygon points="0,0 -6,-3.2 -6,3.2" />
              )}
            </g>
          </g>
        </g>
      ))}
    </>
  );
});

export default function WorldMap({ entities, flows, loading, error, onRetry, unlocated, wheelZoomMode = "modifier" }: WorldMapProps) {
  const { t, locale } = useI18n();
  const reducedMotion = useReducedMotion();
  const canvasRef = useRef<HTMLDivElement | null>(null);
  const svgRef = useRef<SVGSVGElement | null>(null);
  const [projectionMode, setProjectionMode] = useState<MapProjectionMode>(initialProjectionMode);
  const geography = useMemo(() => getWorldGeography(projectionMode), [projectionMode]);
  const [view, setView] = useState<View>({ scale: 1, tx: 0, ty: 0 });
  const viewRef = useRef(view);
  const viewAnimationFrame = useRef<number | null>(null);
  const viewAnimationTarget = useRef<View | null>(null);
  const viewAnimationVelocity = useRef<View>({ scale: 0, tx: 0, ty: 0 });
  const viewAnimationTime = useRef<number | null>(null);
  const viewAnimationKind = useRef<ViewAnimationKind | null>(null);
  const [admin1Geography, setAdmin1Geography] = useState<{ mode: MapProjectionMode; paths: Admin1Path[] } | null>(null);
  const [mapSize, setMapSize] = useState({ width: MAP_WIDTH, height: MAP_HEIGHT });
  const [active, setActive] = useState<{ kind: "entity" | "cluster"; id: string } | null>(null);
  const [activityNow, setActivityNow] = useState(() => Date.now());
  const [viewMoving, setViewMoving] = useState(false);
  const drag = useRef<DragState | null>(null);
  const flowAnchorCache = useRef(new Map<string, { x: number; y: number }>());
  const flowLaneRegistry = useRef<FlowLaneRegistry>(new Map());
  const commandWheelZoom = useMemo(() => {
    if (typeof navigator === "undefined") return false;
    return /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent);
  }, []);

  const hasTransientActivity = useMemo(
    () => entities.some((entity) => !!entity.expires_at)
      || flows.some((flow) => !!flow.expires_at),
    [entities, flows],
  );
  useEffect(() => {
    setActivityNow(Date.now());
    if (!hasTransientActivity) return undefined;
    const timer = window.setInterval(() => setActivityNow(Date.now()), 500);
    return () => window.clearInterval(timer);
  }, [hasTransientActivity, entities, flows]);

  const liveEntities = useMemo(
    () => entities.filter((entity) => {
      const expires = expiresAt(entity.expires_at);
      return expires === null || expires > activityNow;
    }),
    [activityNow, entities],
  );
  const liveEntityIDs = useMemo(() => new Set(liveEntities.map((entity) => entity.id)), [liveEntities]);
  const liveFlows = useMemo(
    () => flows.filter((flow) => {
      const expires = expiresAt(flow.expires_at);
      if (expires !== null && expires <= activityNow) return false;
      if (flow.persistent) return true;
      // Login and generic access routes originate at their transient audit
      // marker. Never leave an orphan route behind if an older response or a
      // future backend regression omits/mismatches the flow expiration.
      return flow.phase === "transfer" || liveEntityIDs.has(flowActivityEntityID(flow));
    }),
    [activityNow, flows, liveEntityIDs],
  );

  const commitView = useCallback((next: View) => {
    viewRef.current = next;
    setView(next);
  }, []);

  const cancelViewAnimation = useCallback(() => {
    if (viewAnimationFrame.current !== null) cancelAnimationFrame(viewAnimationFrame.current);
    viewAnimationFrame.current = null;
    viewAnimationTarget.current = null;
    viewAnimationVelocity.current = { scale: 0, tx: 0, ty: 0 };
    viewAnimationTime.current = null;
    viewAnimationKind.current = null;
    setViewMoving(false);
  }, []);

  const animateViewTo = useCallback((requested: View) => {
    const target = clampView(requested);
    if (viewAnimationKind.current === "inertia") cancelViewAnimation();
    const start = viewRef.current;
    if (
      reducedMotion
      || (Math.abs(start.scale - target.scale) < 0.0001
        && Math.abs(start.tx - target.tx) < 0.01
        && Math.abs(start.ty - target.ty) < 0.01)
    ) {
      cancelViewAnimation();
      commitView(target);
      return;
    }

    viewAnimationTarget.current = target;
    if (viewAnimationFrame.current !== null) return;

    setViewMoving(true);
    viewAnimationKind.current = "spring";
    viewAnimationTime.current = performance.now();
    const tick = (now: number) => {
      const activeTarget = viewAnimationTarget.current;
      if (!activeTarget) {
        viewAnimationFrame.current = null;
        viewAnimationKind.current = null;
        setViewMoving(false);
        return;
      }

      const previousTime = viewAnimationTime.current ?? now;
      const deltaSeconds = Math.min(1 / 30, Math.max(1 / 240, (now - previousTime) / 1000));
      viewAnimationTime.current = now;

      const current = viewRef.current;
      const velocity = viewAnimationVelocity.current;
      let [scale, scaleVelocity] = springStep(current.scale, activeTarget.scale, velocity.scale, deltaSeconds);
      let [tx, txVelocity] = springStep(current.tx, activeTarget.tx, velocity.tx, deltaSeconds);
      let [ty, tyVelocity] = springStep(current.ty, activeTarget.ty, velocity.ty, deltaSeconds);
      const next = clampView({ scale, tx, ty });

      if (next.scale !== scale) scaleVelocity = 0;
      if (next.tx !== tx) txVelocity = 0;
      if (next.ty !== ty) tyVelocity = 0;
      scale = next.scale;
      tx = next.tx;
      ty = next.ty;
      viewAnimationVelocity.current = { scale: scaleVelocity, tx: txVelocity, ty: tyVelocity };
      commitView({ scale, tx, ty });

      const settled = Math.abs(scale - activeTarget.scale) < 0.0005
        && Math.abs(tx - activeTarget.tx) < 0.25
        && Math.abs(ty - activeTarget.ty) < 0.25
        && Math.abs(scaleVelocity) < 0.001
        && Math.abs(txVelocity) < 0.6
        && Math.abs(tyVelocity) < 0.6;
      if (settled) {
        viewAnimationFrame.current = null;
        viewAnimationTarget.current = null;
        viewAnimationVelocity.current = { scale: 0, tx: 0, ty: 0 };
        viewAnimationTime.current = null;
        viewAnimationKind.current = null;
        commitView(activeTarget);
        setViewMoving(false);
        return;
      }

      viewAnimationFrame.current = requestAnimationFrame(tick);
    };
    viewAnimationFrame.current = requestAnimationFrame(tick);
  }, [cancelViewAnimation, commitView, reducedMotion]);

  const startPanInertia = useCallback((requestedVelocityX: number, requestedVelocityY: number) => {
    cancelViewAnimation();
    if (reducedMotion) return;

    const requestedSpeed = Math.hypot(requestedVelocityX, requestedVelocityY);
    if (requestedSpeed < PAN_INERTIA_MIN_SPEED) return;
    const speedLimit = Math.min(1, PAN_INERTIA_MAX_SPEED / requestedSpeed);
    viewAnimationVelocity.current = {
      scale: 0,
      tx: requestedVelocityX * speedLimit,
      ty: requestedVelocityY * speedLimit,
    };
    viewAnimationKind.current = "inertia";
    viewAnimationTime.current = performance.now();
    setViewMoving(true);

    const tick = (now: number) => {
      const previousTime = viewAnimationTime.current ?? now;
      const deltaSeconds = Math.min(1 / 30, Math.max(1 / 240, (now - previousTime) / 1000));
      viewAnimationTime.current = now;

      const decay = Math.exp(-PAN_INERTIA_FRICTION * deltaSeconds);
      let velocityX = viewAnimationVelocity.current.tx * decay;
      let velocityY = viewAnimationVelocity.current.ty * decay;
      const current = viewRef.current;
      const requested = {
        ...current,
        tx: current.tx + velocityX * deltaSeconds,
        ty: current.ty + velocityY * deltaSeconds,
      };
      const next = clampView(requested);
      if (next.tx !== requested.tx) velocityX = 0;
      if (next.ty !== requested.ty) velocityY = 0;
      viewAnimationVelocity.current = { scale: 0, tx: velocityX, ty: velocityY };
      commitView(next);

      if (Math.hypot(velocityX, velocityY) < PAN_INERTIA_STOP_SPEED) {
        viewAnimationFrame.current = null;
        viewAnimationVelocity.current = { scale: 0, tx: 0, ty: 0 };
        viewAnimationTime.current = null;
        viewAnimationKind.current = null;
        setViewMoving(false);
        return;
      }
      viewAnimationFrame.current = requestAnimationFrame(tick);
    };
    viewAnimationFrame.current = requestAnimationFrame(tick);
  }, [cancelViewAnimation, commitView, reducedMotion]);

  useEffect(() => cancelViewAnimation, [cancelViewAnimation]);

  useEffect(() => {
    if (!reducedMotion || viewAnimationKind.current === null) return;
    const target = viewAnimationTarget.current;
    cancelViewAnimation();
    if (target) commitView(target);
  }, [cancelViewAnimation, commitView, reducedMotion]);

  useEffect(() => {
    try {
      window.localStorage.setItem(PROJECTION_STORAGE_KEY, projectionMode);
    } catch {
      // localStorage may be unavailable; the in-memory preference still works.
    }
  }, [projectionMode]);

  const shouldLoadAdmin1 = view.scale >= ADMIN1_LOAD_SCALE;
  useEffect(() => {
    if (!shouldLoadAdmin1) return undefined;
    let active = true;
    getAdmin1Paths(projectionMode)
      .then((paths) => {
        if (active) setAdmin1Geography({ mode: projectionMode, paths });
      })
      .catch((error) => {
        if (active) console.warn("Failed to load map admin boundaries", error);
      });
    return () => {
      active = false;
    };
  }, [projectionMode, shouldLoadAdmin1]);

  useEffect(() => {
    const svg = svgRef.current;
    if (!svg) return undefined;
    const measure = () => {
      const rect = svg.getBoundingClientRect();
      if (rect.width > 0 && rect.height > 0) setMapSize({ width: rect.width, height: rect.height });
    };
    measure();
    if (typeof ResizeObserver !== "undefined") {
      const observer = new ResizeObserver(measure);
      observer.observe(svg);
      return () => observer.disconnect();
    }
    window.addEventListener("resize", measure);
    return () => window.removeEventListener("resize", measure);
  }, []);

  const projected = useMemo<ProjectedEntity[]>(() => {
    const out: ProjectedEntity[] = [];
    for (const entity of liveEntities) {
      const point = geography.projectPoint(entity.lon, entity.lat);
      if (!point) continue;
      out.push({ entity, x: point[0], y: point[1], priority: entityPriority(entity) });
    }
    return out;
  }, [geography, liveEntities]);

  const clusters = useMemo(() => {
    const grouped = clusterEntities(projected, MERGE_PX / view.scale);
    return view.scale >= MAX_SCALE - 0.01 ? spreadClusters(grouped, view.scale) : grouped;
  }, [projected, view.scale]);

  const flowAnchors = useMemo(() => {
    const next = clusterEntityAnchors(clusters);
    if (sameEntityAnchors(flowAnchorCache.current, next)) return flowAnchorCache.current;
    flowAnchorCache.current = next;
    return next;
  }, [clusters]);

  const projectedFlows = useMemo<{ paths: ProjectedFlow[]; local: ProjectedLocalFlow[] }>(() => {
    const routes: ProjectableFlowRoute[] = [];
    for (const flow of liveFlows) {
      const projectedFrom = geography.projectPoint(flow.from.lon, flow.from.lat);
      const projectedTo = geography.projectPoint(flow.to.lon, flow.to.lat);
      if (!projectedFrom || !projectedTo) continue;
      const fromAnchor = flow.from_entity_id ? flowAnchors.get(flow.from_entity_id) : undefined;
      const toAnchor = flow.to_entity_id ? flowAnchors.get(flow.to_entity_id) : undefined;
      const [x1, y1] = fromAnchor ? [fromAnchor.x, fromAnchor.y] : projectedFrom;
      const [x2, y2] = toAnchor ? [toAnchor.x, toAnchor.y] : projectedTo;
      const sameEntity = !!flow.from_entity_id && flow.from_entity_id === flow.to_entity_id;
      const sameRawLocation = Math.hypot(projectedTo[0] - projectedFrom[0], projectedTo[1] - projectedFrom[1]) < 0.5;
      const activityAtDestination = !!flow.from_entity_id?.startsWith("activity-") && !!flow.to_entity_id;
      const sameLabel = !!flow.from_label && flow.from_label === flow.to_label;
      const semanticallyLocal = sameEntity || (sameRawLocation && (activityAtDestination || sameLabel));
      const parsed = Date.parse(flow.ts);
      routes.push({
        id: flow.id,
        flow,
        timestampMs: Number.isFinite(parsed) ? parsed : 0,
        x1,
        y1,
        x2,
        y2,
        localAnchor: semanticallyLocal ? { x: x2, y: y2 } : undefined,
      });
    }
    const localRoutes: ProjectableFlowRoute[] = [];
    const pathRoutes: ProjectableFlowRoute[] = [];
    for (const route of routes) {
      (route.localAnchor || isLocalFlowRoute(route) ? localRoutes : pathRoutes).push(route);
    }
    const lanes = assignFlowLanes(pathRoutes, flowLaneRegistry.current);
    const paths: ProjectedFlow[] = [];
    for (const route of pathRoutes) {
      const lane = lanes.get(route.id) ?? 0;
      const curve = buildFlowCurve(route, lane);
      if (!curve) continue;
      paths.push({ flow: route.flow, ...curve, lane, timestampMs: route.timestampMs });
    }
    // Persistent topology paints first; recent audit activity stays on top.
    paths.sort((left, right) => Number(right.flow.persistent) - Number(left.flow.persistent)
      || left.timestampMs - right.timestampMs);
    const local = localRoutes.map((route): ProjectedLocalFlow => ({
      flow: route.flow,
      x: route.localAnchor?.x ?? route.x1,
      y: route.localAnchor?.y ?? route.y1,
      timestampMs: route.timestampMs,
    })).sort((left, right) => Number(right.flow.persistent) - Number(left.flow.persistent)
      || left.timestampMs - right.timestampMs);
    return { paths, local };
  }, [flowAnchors, geography, liveFlows]);

  const k = 1 / view.scale;
  const flowScaleStyle = useMemo(
    () => ({ "--map-inverse-scale": String(k) }) as CSSProperties,
    [k],
  );

  const toSvgPoint = useCallback((clientX: number, clientY: number): [number, number] => {
    const svg = svgRef.current;
    if (!svg) return [0, 0];
    const rect = svg.getBoundingClientRect();
    const scale = Math.min(rect.width / MAP_WIDTH, rect.height / MAP_HEIGHT) || 1;
    const offsetX = (rect.width - MAP_WIDTH * scale) / 2;
    const offsetY = (rect.height - MAP_HEIGHT * scale) / 2;
    const px = (clientX - rect.left - offsetX) / scale;
    const py = (clientY - rect.top - offsetY) / scale;
    return [px, py];
  }, []);

  const zoomAt = useCallback((px: number, py: number, factor: number) => {
    const current = viewAnimationTarget.current ?? viewRef.current;
    const nextScale = Math.min(MAX_SCALE, Math.max(MIN_SCALE, current.scale * factor));
    if (nextScale === current.scale) return;
    const wx = (px - current.tx) / current.scale;
    const wy = (py - current.ty) / current.scale;
    animateViewTo({ scale: nextScale, tx: px - wx * nextScale, ty: py - wy * nextScale });
  }, [animateViewTo]);

  const zoomToPoint = useCallback((x: number, y: number, targetScale: number) => {
    const scale = Math.min(MAX_SCALE, Math.max(MIN_SCALE, targetScale));
    animateViewTo({ scale, tx: MAP_WIDTH / 2 - x * scale, ty: MAP_HEIGHT / 2 - y * scale });
  }, [animateViewTo]);

  const toggleProjection = useCallback(() => {
    cancelViewAnimation();
    setProjectionMode((current) => (current === "curved" ? "flat" : "curved"));
    commitView({ scale: 1, tx: 0, ty: 0 });
    setActive(null);
  }, [cancelViewAnimation, commitView]);

  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return undefined;
    const onWheel = (event: WheelEvent) => {
      if (wheelZoomMode === "modifier") {
        const modifierPressed = commandWheelZoom ? event.metaKey : event.ctrlKey;
        if (!modifierPressed) return;
      }
      event.preventDefault();
      const [px, py] = toSvgPoint(event.clientX, event.clientY);
      zoomAt(px, py, event.deltaY < 0 ? 1.2 : 1 / 1.2);
    };
    canvas.addEventListener("wheel", onWheel, { passive: false });
    return () => canvas.removeEventListener("wheel", onWheel);
  }, [commandWheelZoom, toSvgPoint, wheelZoomMode, zoomAt]);

  const onPointerDown = useCallback((event: React.PointerEvent<SVGSVGElement>) => {
    if (event.button !== 0) return;
    cancelViewAnimation();
    const now = performance.now();
    // Record the gesture start but do NOT capture the pointer yet — capturing on
    // pointerdown would steal the follow-up click from markers and clusters. We
    // only take capture once the pointer actually moves into a pan.
    drag.current = {
      startX: event.clientX,
      startY: event.clientY,
      lastX: event.clientX,
      lastY: event.clientY,
      lastAt: now,
      velocityX: 0,
      velocityY: 0,
      moved: false,
      pointerId: event.pointerId,
      captured: false,
    };
  }, [cancelViewAnimation]);

  const onPointerMove = useCallback((event: React.PointerEvent<SVGSVGElement>) => {
    const state = drag.current;
    if (!state) return;
    if (!state.moved && Math.abs(event.clientX - state.startX) < 3 && Math.abs(event.clientY - state.startY) < 3) return;
    if (!state.moved) setViewMoving(true);
    state.moved = true;
    if (!state.captured) {
      (event.currentTarget as SVGSVGElement).setPointerCapture?.(state.pointerId);
      state.captured = true;
    }
    const rect = svgRef.current?.getBoundingClientRect();
    const scale = rect ? Math.min(rect.width / MAP_WIDTH, rect.height / MAP_HEIGHT) || 1 : 1;
    const now = performance.now();
    const deltaSeconds = Math.min(0.1, Math.max(1 / 240, (now - state.lastAt) / 1000));
    const dx = (event.clientX - state.lastX) / scale;
    const dy = (event.clientY - state.lastY) / scale;
    const current = viewRef.current;
    const next = clampView({ ...current, tx: current.tx + dx, ty: current.ty + dy });
    const instantaneousVelocityX = (next.tx - current.tx) / deltaSeconds;
    const instantaneousVelocityY = (next.ty - current.ty) / deltaSeconds;
    const response = 1 - Math.exp(-deltaSeconds / PAN_VELOCITY_RESPONSE_SECONDS);
    state.velocityX += (instantaneousVelocityX - state.velocityX) * response;
    state.velocityY += (instantaneousVelocityY - state.velocityY) * response;
    state.lastX = event.clientX;
    state.lastY = event.clientY;
    state.lastAt = now;
    commitView(next);
  }, [commitView]);

  const onPointerUp = useCallback((event: React.PointerEvent<SVGSVGElement>) => {
    const state = drag.current;
    if (state?.captured) (event.currentTarget as SVGSVGElement).releasePointerCapture?.(state.pointerId);
    drag.current = null;
    if (!state?.moved || event.type === "pointercancel") {
      setViewMoving(false);
      return;
    }
    const idleSeconds = Math.max(0, (performance.now() - state.lastAt) / 1000);
    const idleDecay = Math.exp(-PAN_INERTIA_FRICTION * idleSeconds);
    startPanInertia(state.velocityX * idleDecay, state.velocityY * idleDecay);
  }, [startPanInertia]);

  const locationLabel = useCallback(
    (entity: OverviewMapEntity): string => {
      if (entity.coordinate_precision === "core") return t("admin.overview.map.location.core");
      const loc = entity.geo?.locales?.[locale] ?? entity.geo?.locales?.en ?? entity.geo?.locales?.zh;
      const parts = [loc?.country, loc?.region, loc?.city].filter(Boolean);
      if (parts.length) return parts.join(" / ");
      return entity.geo?.country_code || t("geo.unknown");
    },
    [locale, t],
  );

  const typeLabel = useCallback((type: OverviewMapEntityType) => t(`admin.overview.map.type.${type}`), [t]);
  const statusLabel = useCallback((status: OverviewMapEntityStatus) => t(`admin.overview.map.status.${status}`), [t]);
  const entityStateLabel = useCallback(
    (entity: OverviewMapEntity) => entity.outcome
      ? t(`admin.overview.map.flow.${entity.outcome}`)
      : statusLabel(entity.status),
    [statusLabel, t],
  );

  const view0 = view.scale === 1 && view.tx === 0 && view.ty === 0;
  const located = projected.length;
  const hasVisibleMapContent = located > 0;
  const totalUnlocated = (unlocated?.nodes ?? 0) + (unlocated?.players ?? 0) + (unlocated?.activity ?? 0);

  const viewport = useMemo(() => ({
    left: (-view.tx) / view.scale,
    top: (-view.ty) / view.scale,
    right: (MAP_WIDTH - view.tx) / view.scale,
    bottom: (MAP_HEIGHT - view.ty) / view.scale,
  }), [view]);

  // Viewport culling keeps the DOM small when zoomed into a dense region.
  const visible = useMemo(() => {
    const margin = 40 / view.scale;
    return clusters.filter((cluster) => cluster.x >= viewport.left - margin
      && cluster.x <= viewport.right + margin
      && cluster.y >= viewport.top - margin
      && cluster.y <= viewport.bottom + margin);
  }, [clusters, view.scale, viewport]);

  const visibleAdmin1Levels = useMemo(() => {
    if (admin1Geography?.mode !== projectionMode) return [];
    const levels = new Map<number, Admin1Path[]>();
    const margin = 2 / view.scale;
    for (const path of admin1Geography.paths) {
      if (view.scale < path.minScale) continue;
      const [[left, top], [right, bottom]] = path.bounds;
      if (right < viewport.left - margin || left > viewport.right + margin
        || bottom < viewport.top - margin || top > viewport.bottom + margin) continue;
      const paths = levels.get(path.minScale);
      if (paths) paths.push(path);
      else levels.set(path.minScale, [path]);
    }
    return [...levels.entries()].map(([minScale, paths]) => ({ minScale, paths }));
  }, [admin1Geography, projectionMode, view.scale, viewport]);

  const activeDetail = useMemo(() => {
    if (!active) return null;
    if (active.kind === "cluster") return clusters.find((c) => c.id === active.id) ?? null;
    const rendered = clusters.find((cluster) => cluster.members.length === 1 && cluster.leader.entity.id === active.id);
    if (rendered) return { ...rendered.leader, x: rendered.x, y: rendered.y };
    return projected.find((p) => p.entity.id === active.id) ?? null;
  }, [active, clusters, projected]);

  const hoverPlacement = useMemo<HoverPlacement | null>(() => {
    if (!activeDetail) return null;
    const screenScale = Math.min(mapSize.width / MAP_WIDTH, mapSize.height / MAP_HEIGHT) || 1;
    const offsetX = (mapSize.width - MAP_WIDTH * screenScale) / 2;
    const offsetY = (mapSize.height - MAP_HEIGHT * screenScale) / 2;
    const anchorX = offsetX + (activeDetail.x * view.scale + view.tx) * screenScale;
    const anchorY = offsetY + (activeDetail.y * view.scale + view.ty) * screenScale;
    const width = Math.max(0, Math.min(HOVER_CARD_WIDTH, mapSize.width - HOVER_CARD_MARGIN * 2));
    const left = Math.max(
      HOVER_CARD_MARGIN,
      Math.min(mapSize.width - width - HOVER_CARD_MARGIN, anchorX - width / 2),
    );
    const roomAbove = anchorY - HOVER_CARD_GAP - HOVER_CARD_MARGIN;
    const roomBelow = mapSize.height - anchorY - HOVER_CARD_GAP - HOVER_CARD_MARGIN;
    const below = roomAbove < HOVER_CARD_HEIGHT && roomBelow > roomAbove;
    const tipX = Math.max(14, Math.min(width - 14, anchorX - left));
    const position = below
      ? { top: anchorY + HOVER_CARD_GAP }
      : { bottom: mapSize.height - anchorY + HOVER_CARD_GAP };
    return {
      below,
      style: {
        left,
        width,
        ...position,
        "--map-tip-x": `${tipX}px`,
      },
    };
  }, [activeDetail, mapSize, view]);

  return (
    <div className={`overview-map${viewMoving ? " is-view-moving" : ""}`} data-projection={projectionMode} data-testid="overview-map">
      <div ref={canvasRef} className="overview-map__canvas">
        {error ? (
          <div className="overview-map__overlay">
            <ErrorState error={error} onRetry={onRetry} />
          </div>
        ) : null}
        {loading && !hasVisibleMapContent ? (
          <div className="overview-map__overlay overview-map__overlay--skeleton">
            <Skeleton height={MAP_HEIGHT} radius={8} />
          </div>
        ) : null}
        {!loading && !error && !hasVisibleMapContent ? (
          <div className="overview-map__overlay">
            <EmptyState
              icon="globe"
              title={t("admin.overview.map.empty.title")}
              description={
                totalUnlocated > 0
                  ? t("admin.overview.map.empty.unlocated")
                  : t("admin.overview.map.empty.desc")
              }
            />
          </div>
        ) : null}

        <svg
          ref={svgRef}
          className="overview-map__svg"
          viewBox={`0 0 ${MAP_WIDTH} ${MAP_HEIGHT}`}
          role="group"
          aria-label={t("admin.overview.map.aria")}
          data-wheel-modifier={wheelZoomMode === "direct" ? "none" : commandWheelZoom ? "meta" : "control"}
          preserveAspectRatio="xMidYMid meet"
          onPointerDown={onPointerDown}
          onPointerMove={onPointerMove}
          onPointerUp={onPointerUp}
          onPointerCancel={onPointerUp}
          onPointerLeave={(event) => {
            setActive(null);
            if (!drag.current?.captured) onPointerUp(event);
          }}
        >
          <g key={projectionMode} className="map-projection">
            <g transform={`translate(${view.tx} ${view.ty}) scale(${view.scale})`}>
              <BaseGeographyLayer spherePath={geography.spherePath} countryPaths={geography.countryPaths} />

              <g className="map-admin1-boundaries" aria-hidden="true">
                {visibleAdmin1Levels.map((level) => (
                  <g key={level.minScale} className="map-admin1-level">
                    {level.paths.map((path) => <path key={path.id} d={path.d} className="map-admin1" />)}
                  </g>
                ))}
              </g>

              <g className="map-flows" style={flowScaleStyle}>
                <FlowPaths flows={projectedFlows.paths} activityNow={activityNow} reducedMotion={reducedMotion} viewMoving={viewMoving} />
                <LocalFlowPulses flows={projectedFlows.local} activityNow={activityNow} reducedMotion={reducedMotion} viewMoving={viewMoving} />
              </g>

              <g className="map-spider-lines" aria-hidden="true">
                {visible.map((cluster) => cluster.spreadFrom ? (
                  <line
                    key={`spread-${cluster.id}`}
                    x1={cluster.spreadFrom.x}
                    y1={cluster.spreadFrom.y}
                    x2={cluster.x}
                    y2={cluster.y}
                    className="map-spider-line"
                  />
                ) : null)}
              </g>

              <g className="map-markers">
              {visible.map((cluster) => {
                if (cluster.members.length === 1) {
                  const { entity } = cluster.leader;
                  const { x, y } = cluster;
                  const r = 5 * k;
                  const isActive = active?.kind === "entity" && active.id === entity.id;
                  const transient = !!entity.expires_at;
                  const expiring = isExpiring(entity.expires_at, activityNow);
                  const tone = entityTone(entity);
                  const label = `${entity.name} · ${typeLabel(entity.type)} · ${entityStateLabel(entity)} · ${locationLabel(entity)}`;
                  return (
                    <g
                      key={entity.id}
                      className={`map-marker map-marker--${tone} map-marker--${entity.type}${transient ? " map-marker--transient" : ""}${expiring ? " is-expiring" : ""}${isActive ? " is-active" : ""}`}
                      tabIndex={0}
                      role="img"
                      aria-label={label}
                      onFocus={() => setActive({ kind: "entity", id: entity.id })}
                      onBlur={() => setActive((cur) => (cur?.id === entity.id ? null : cur))}
                      onMouseEnter={() => setActive({ kind: "entity", id: entity.id })}
                      onMouseLeave={() => setActive((cur) => (cur?.id === entity.id ? null : cur))}
                    >
                      <circle cx={x} cy={y} r={9 * k} className="map-marker__hit" />
                      {markerShape(entity.type, x, y, r, entity.id, "")}
                      {transient ? (
                        <circle cx={x} cy={y} r={9 * k} className="map-marker__activity" style={{ strokeWidth: 1.4 * k }} />
                      ) : null}
                      {entity.status === "degraded" ? (
                        <circle cx={x} cy={y} r={8 * k} className="map-marker__alert" style={{ strokeWidth: 1.4 * k }} />
                      ) : null}
                    </g>
                  );
                }
                const count = cluster.members.length;
                const r = Math.min(15, 8 + Math.log2(count) * 2.2) * k;
                const isActive = active?.kind === "cluster" && active.id === cluster.id;
                const transient = cluster.members.some((member) => !!member.entity.expires_at);
                const expiring = transient && cluster.members.every((member) => !!member.entity.expires_at && isExpiring(member.entity.expires_at, activityNow));
                const label = t("admin.overview.map.cluster.aria", `${count} entities`)
                  .replace("{count}", String(count));
                return (
                  <g
                    key={cluster.id}
                    className={`map-cluster map-cluster--${cluster.tone}${transient ? " map-cluster--transient" : ""}${expiring ? " is-expiring" : ""}${isActive ? " is-active" : ""}`}
                    tabIndex={0}
                    role="button"
                    aria-label={label}
                    onFocus={() => setActive({ kind: "cluster", id: cluster.id })}
                    onBlur={() => setActive((cur) => (cur?.id === cluster.id ? null : cur))}
                    onMouseEnter={() => setActive({ kind: "cluster", id: cluster.id })}
                    onMouseLeave={() => setActive((cur) => (cur?.id === cluster.id ? null : cur))}
                    onClick={(event) => {
                      event.stopPropagation();
                      zoomToPoint(cluster.x, cluster.y, Math.min(MAX_SCALE, view.scale * 2.2));
                    }}
                    onKeyDown={(event) => {
                      if (event.key === "Enter" || event.key === " ") {
                        event.preventDefault();
                        zoomToPoint(cluster.x, cluster.y, Math.min(MAX_SCALE, view.scale * 2.2));
                      }
                    }}
                  >
                    <circle cx={cluster.x} cy={cluster.y} r={r} className="map-cluster__bubble" style={{ strokeWidth: 1.5 * k }} />
                    {transient ? (
                      <circle cx={cluster.x} cy={cluster.y} r={r + 5 * k} className="map-marker__activity" style={{ strokeWidth: 1.4 * k }} />
                    ) : null}
                    <text x={cluster.x} y={cluster.y} className="map-cluster__count" style={{ fontSize: 9 * k }}>
                      {count > 999 ? "999+" : count}
                    </text>
                  </g>
                );
              })}
              </g>
            </g>
          </g>
        </svg>

        <div className="overview-map__zoom" role="group" aria-label={t("admin.overview.map.zoom.group")}>
          <button
            type="button"
            className="overview-map__projection"
            aria-label={t("admin.overview.map.projection.toggle")}
            aria-pressed={projectionMode === "curved"}
            title={t(`admin.overview.map.projection.${projectionMode}`)}
            data-testid="overview-map-projection-toggle"
            onClick={toggleProjection}
          >
            <Icon name={projectionMode === "curved" ? "globe" : "map"} size={16} />
          </button>
          <span className="overview-map__zoom-separator" aria-hidden="true" />
          <button type="button" aria-label={t("admin.overview.map.zoom.in")} title={t("admin.overview.map.zoom.in")} onClick={() => zoomAt(MAP_WIDTH / 2, MAP_HEIGHT / 2, 1.4)}>
            <Icon name="plus" size={16} />
          </button>
          <button type="button" aria-label={t("admin.overview.map.zoom.out")} title={t("admin.overview.map.zoom.out")} onClick={() => zoomAt(MAP_WIDTH / 2, MAP_HEIGHT / 2, 1 / 1.4)}>
            <span className="overview-map__minus" aria-hidden="true" />
          </button>
          <button type="button" aria-label={t("admin.overview.map.zoom.reset")} title={t("admin.overview.map.zoom.reset")} disabled={view0} onClick={() => animateViewTo({ scale: 1, tx: 0, ty: 0 })}>
            <Icon name="refresh" size={15} />
          </button>
        </div>

        {activeDetail && hoverPlacement ? (
          <MapHoverCard
            detail={activeDetail}
            typeLabel={typeLabel}
            statusLabel={statusLabel}
            locationLabel={locationLabel}
            placement={hoverPlacement}
          />
        ) : null}

        <MapLegend />
      </div>
    </div>
  );
}

function MapLegend() {
  const { t } = useI18n();
  return (
    <div className="overview-map__legend" aria-label={t("admin.overview.map.legend")}>
      <div className="overview-map__legend-group">
        {ENTITY_TYPES.map((type) => (
          <span key={type} className="overview-map__legend-item">
            <svg width="14" height="14" viewBox="0 0 14 14" aria-hidden="true" className="overview-map__legend-icon">
              {markerShape(type, 7, 7, 4.5, `legend-${type}`, "")}
            </svg>
            {t(`admin.overview.map.type.${type}`)}
          </span>
        ))}
      </div>
      <div className="overview-map__legend-group">
        <span className="overview-map__legend-item">
          <span className="overview-map__legend-line overview-map__legend-line--login" aria-hidden="true" />
          {t("admin.overview.map.flow.login")}
        </span>
        <span className="overview-map__legend-item">
          <span className="overview-map__legend-line overview-map__legend-line--transfer" aria-hidden="true" />
          {t("admin.overview.map.flow.transfer")}
        </span>
        <span className="overview-map__legend-item">
          <span className="overview-map__legend-line overview-map__legend-line--access" aria-hidden="true" />
          {t("admin.overview.map.flow.access")}
        </span>
        <span className="overview-map__legend-item">
          <span className="overview-map__legend-line overview-map__legend-line--connection" aria-hidden="true" />
          {t("admin.overview.map.flow.connection")}
        </span>
        <span className="overview-map__legend-item">
          <span className="overview-map__legend-local" aria-hidden="true" />
          {t("admin.overview.map.flow.local")}
        </span>
        <span className="overview-map__legend-item">
          <span className="overview-map__legend-swatch overview-map__legend-swatch--success" aria-hidden="true" />
          {t("admin.overview.map.flow.success")}
        </span>
        <span className="overview-map__legend-item">
          <span className="overview-map__legend-swatch overview-map__legend-swatch--neutral" aria-hidden="true" />
          {t("admin.overview.map.flow.neutral")}
        </span>
        <span className="overview-map__legend-item">
          <span className="overview-map__legend-swatch overview-map__legend-swatch--fail" aria-hidden="true" />
          {t("admin.overview.map.flow.failure")}
        </span>
      </div>
    </div>
  );
}

interface MapHoverCardProps {
  detail: ProjectedEntity | MapCluster;
  typeLabel: (type: OverviewMapEntityType) => string;
  statusLabel: (status: OverviewMapEntityStatus) => string;
  locationLabel: (entity: OverviewMapEntity) => string;
  placement: HoverPlacement;
}

function MapHoverCard({ detail, typeLabel, statusLabel, locationLabel, placement }: MapHoverCardProps) {
  const { t } = useI18n();
  const isCluster = "members" in detail;
  return (
    <div
      className={`overview-map__detail${placement.below ? " is-below" : ""}`}
      style={placement.style}
      role="status"
      aria-hidden="true"
    >
      {isCluster ? (
        <>
          <div className="overview-map__detail-title">{t("admin.overview.map.cluster.title")}</div>
          <div className="overview-map__detail-sub">
            {t("admin.overview.map.cluster.members").replace("{count}", String(detail.members.length))}
          </div>
          <ul className="overview-map__detail-counts">
            {ENTITY_TYPES.filter((type) => detail.counts[type] > 0).map((type) => (
              <li key={type}>
                <span>{typeLabel(type)}</span>
                <strong>{detail.counts[type]}</strong>
              </li>
            ))}
          </ul>
          <div className="overview-map__detail-hint">{t("admin.overview.map.cluster.hint")}</div>
        </>
      ) : (
        <>
          <div className="overview-map__detail-title" title={detail.entity.name}>{detail.entity.name}</div>
          <div className="overview-map__detail-sub">
            <span className={`map-dot map-dot--${entityTone(detail.entity)}`} aria-hidden="true" />
            {typeLabel(detail.entity.type)} · {detail.entity.outcome
              ? t(`admin.overview.map.flow.${detail.entity.outcome}`)
              : statusLabel(detail.entity.status)}
          </div>
          <div className="overview-map__detail-loc">{locationLabel(detail.entity)}</div>
          {detail.entity.coordinate_precision === "country" ? (
            <div className="overview-map__detail-precision">{t("admin.overview.map.location.country")}</div>
          ) : null}
          {detail.entity.coordinate_precision === "core" ? (
            <div className="overview-map__detail-precision">{t("admin.overview.map.location.core")}</div>
          ) : null}
          {detail.entity.destination_label ? (
            <div className="overview-map__detail-route">
              <span className="overview-map__route-line" aria-hidden="true" />
              <span>{t("admin.overview.map.destination").replace("{target}", detail.entity.destination_label)}</span>
            </div>
          ) : null}
          {detail.entity.event_type ? (
            <div className="overview-map__detail-event">{detail.entity.event_type}</div>
          ) : null}
          {detail.entity.geo?.isp || detail.entity.geo?.asn ? (
            <div className="overview-map__detail-net">
              {[detail.entity.geo?.isp, detail.entity.geo?.asn].filter(Boolean).join(" · ")}
            </div>
          ) : null}
          <EntityMetrics entity={detail.entity} />
        </>
      )}
    </div>
  );
}

function EntityMetrics({ entity }: { entity: OverviewMapEntity }) {
  const { t } = useI18n();
  const metrics = entity.metrics;
  if (!metrics) return null;
  const rows: Array<{ label: string; value: string }> = [];
  if (typeof metrics.online_players === "number") {
    rows.push({ label: t("admin.overview.map.metric.players"), value: String(metrics.online_players) });
  }
  if (typeof metrics.active_transfers === "number") {
    rows.push({ label: t("admin.overview.map.metric.transfers"), value: String(metrics.active_transfers) });
  }
  if (typeof metrics.egress_bytes_per_second === "number" && metrics.egress_bytes_per_second > 0) {
    rows.push({ label: t("admin.overview.map.metric.egress"), value: `${formatBytes(metrics.egress_bytes_per_second)}/s` });
  }
  if (typeof metrics.success_rate === "number") {
    rows.push({ label: t("admin.overview.map.metric.success"), value: `${(metrics.success_rate * 100).toFixed(1)}%` });
  }
  if (!rows.length) return null;
  return (
    <ul className="overview-map__detail-metrics">
      {rows.map((row) => (
        <li key={row.label}>
          <span>{row.label}</span>
          <strong>{row.value}</strong>
        </li>
      ))}
    </ul>
  );
}

function formatBytes(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  const index = Math.min(Math.floor(Math.log(value) / Math.log(1024)), units.length - 1);
  return `${(value / 1024 ** index).toFixed(index === 0 ? 0 : 1)} ${units[index]}`;
}
