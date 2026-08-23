import { geoPath } from "d3-geo";
import { feature } from "topojson-client";
import admin1DataUrl from "./data/admin1-10m.json?url";
import { createWorldProjection, type MapProjectionMode } from "./worldGeography";

// Natural Earth Admin-1 boundary lines, public domain, pinned to commit
// ca96624a56bd078437bca8184e78163e5039ad19. The source GeoJSON is quantized
// and simplified to 20% with mapshaper 0.6.113; only country and MIN_ZOOM are retained.
export const ADMIN1_LOAD_SCALE = 1.8;

const DETAIL_LEVELS = [
  { sourceMaxZoom: 4.7, minScale: 2.3 },
  { sourceMaxZoom: 6.7, minScale: 3.8 },
  { sourceMaxZoom: 8.7, minScale: 6.5 },
  { sourceMaxZoom: 11, minScale: 10.5 },
] as const;
const LAST_DETAIL_LEVEL = DETAIL_LEVELS[DETAIL_LEVELS.length - 1]!;

interface Admin1Properties {
  ADM0_A3?: string;
  MIN_ZOOM?: number;
}

interface Admin1Feature {
  type: "Feature";
  geometry: unknown | null;
  properties?: Admin1Properties;
}

interface Admin1Collection {
  type: "FeatureCollection";
  features: Admin1Feature[];
}

export interface Admin1Path {
  id: string;
  minScale: number;
  d: string;
  bounds: [[number, number], [number, number]];
}

let collectionPromise: Promise<Admin1Collection> | null = null;
const projectedCache = new Map<MapProjectionMode, Promise<Admin1Path[]>>();

function loadCollection(): Promise<Admin1Collection> {
  if (collectionPromise) return collectionPromise;
  collectionPromise = fetch(admin1DataUrl, { cache: "force-cache" })
    .then(async (response) => {
      if (!response.ok) throw new Error(`admin boundary data returned HTTP ${response.status}`);
      const topology = await response.json() as {
        objects?: Record<string, unknown>;
      };
      const object = topology.objects?.admin1;
      if (!object) throw new Error("admin boundary topology is missing admin1");
      return feature(topology as never, object as never) as unknown as Admin1Collection;
    })
    .catch((error) => {
      collectionPromise = null;
      throw error;
    });
  return collectionPromise;
}

function levelFor(sourceMinZoom: number): (typeof DETAIL_LEVELS)[number] {
  return DETAIL_LEVELS.find((level) => sourceMinZoom <= level.sourceMaxZoom)
    ?? LAST_DETAIL_LEVEL;
}

/** Lazily loads and projects Admin-1 lines, grouped by country and detail level for culling. */
export function getAdmin1Paths(mode: MapProjectionMode): Promise<Admin1Path[]> {
  const existing = projectedCache.get(mode);
  if (existing) return existing;

  const pending = loadCollection().then((collection) => {
    const groups = new Map<string, { country: string; minScale: number; features: Admin1Feature[] }>();
    for (const item of collection.features) {
      if (!item.geometry) continue;
      const country = item.properties?.ADM0_A3?.trim() || "unknown";
      const sourceMinZoom = Number(item.properties?.MIN_ZOOM) || LAST_DETAIL_LEVEL.sourceMaxZoom;
      const level = levelFor(sourceMinZoom);
      const key = `${country}:${level.minScale}`;
      const group = groups.get(key);
      if (group) group.features.push(item);
      else groups.set(key, { country, minScale: level.minScale, features: [item] });
    }

    const pathBuilder = geoPath(createWorldProjection(mode));
    const paths: Admin1Path[] = [];
    for (const group of groups.values()) {
      const geometry = { type: "FeatureCollection", features: group.features } as const;
      const d = pathBuilder(geometry as never);
      if (!d) continue;
      const bounds = pathBuilder.bounds(geometry as never) as [[number, number], [number, number]];
      if (!bounds.flat().every(Number.isFinite)) continue;
      paths.push({
        id: `${group.country}:${group.minScale}`,
        minScale: group.minScale,
        d,
        bounds,
      });
    }
    return paths.sort((left, right) => left.minScale - right.minScale || left.id.localeCompare(right.id));
  }).catch((error) => {
    projectedCache.delete(mode);
    throw error;
  });
  projectedCache.set(mode, pending);
  return pending;
}
