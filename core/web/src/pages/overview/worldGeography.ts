// Self-contained world geography for the operational overview map. The country
// outlines are bundled at build time from the pinned `world-atlas` TopoJSON, so
// the map never depends on a runtime tile service. d3-geo owns the projection;
// we only ask it to fit an equal-area world into our fixed SVG viewBox and to
// project [lon, lat] pairs for markers and connection flows.
import { geoEqualEarth, geoEquirectangular, geoPath, type GeoProjection } from "d3-geo";
import { feature } from "topojson-client";
import worldData from "world-atlas/countries-110m.json";

export const MAP_WIDTH = 980;
export const MAP_HEIGHT = 520;

const PAD = 8;

export type MapProjectionMode = "curved" | "flat";

// eslint-disable-next-line @typescript-eslint/no-explicit-any
const topology = worldData as any;
const collection = feature(topology, topology.objects.countries) as unknown as {
  features: unknown[];
};

const sphere = { type: "Sphere" as const };
export interface WorldGeography {
  width: number;
  height: number;
  spherePath: string;
  countryPaths: string[];
  projectPoint: (lon: number, lat: number) => [number, number] | null;
}

const cached = new Map<MapProjectionMode, WorldGeography>();

/** Creates the exact projection shared by countries, admin boundaries and map entities. */
export function createWorldProjection(mode: MapProjectionMode): GeoProjection {
  return (mode === "flat" ? geoEquirectangular() : geoEqualEarth()).fitExtent(
    [
      [PAD, PAD],
      [MAP_WIDTH - PAD, MAP_HEIGHT - PAD],
    ],
    sphere as never,
  );
}

/** Country outlines and matching coordinate projection, cached per map mode. */
export function getWorldGeography(mode: MapProjectionMode): WorldGeography {
  const existing = cached.get(mode);
  if (existing) return existing;
  const projection = createWorldProjection(mode);
  const pathBuilder = geoPath(projection);
  const countryPaths: string[] = [];
  for (const geometry of collection.features) {
    const d = pathBuilder(geometry as never);
    if (d) countryPaths.push(d);
  }
  const geography: WorldGeography = {
    width: MAP_WIDTH,
    height: MAP_HEIGHT,
    spherePath: pathBuilder(sphere as never) ?? "",
    countryPaths,
    projectPoint(lon: number, lat: number): [number, number] | null {
      if (!Number.isFinite(lon) || !Number.isFinite(lat)) return null;
      const point = projection([lon, lat]);
      if (!point) return null;
      const [x, y] = point;
      if (!Number.isFinite(x) || !Number.isFinite(y)) return null;
      return [x, y];
    },
  };
  cached.set(mode, geography);
  return geography;
}
