export type AppearanceMode = 'light' | 'dark' | 'system';

export const APPEARANCE_MODES = ['light', 'dark', 'system'] as const;

export type SidebarTranslucency = 'on' | 'off';

export const SIDEBAR_TRANSLUCENCY_VALUES = ['on', 'off'] as const;

export type SkinMaterial = 'translucent' | 'opaque';
export type SkinVibrancy = 'under-window' | 'sidebar' | null;

export interface SkinTranslucency {
  readonly default: boolean;
  readonly defaultOpacity: number;
  readonly minOpacity: number;
  readonly maxOpacity: number;
  readonly step: number;
}

export const LIGHT_SKIN_IDS = [
  'default-light',
  'porcelain',
  'wisteria',
  'harbor',
  'spruce',
  'terracotta',
] as const;

export const DARK_SKIN_IDS = [
  'default-dark',
  'basalt',
  'lantern',
  'tidewater',
  'fernlight',
  'mulberry',
] as const;

export const SKIN_IDS = [...LIGHT_SKIN_IDS, ...DARK_SKIN_IDS] as const;

export type LightSkinId = (typeof LIGHT_SKIN_IDS)[number];
export type DarkSkinId = (typeof DARK_SKIN_IDS)[number];
export type SkinId = (typeof SKIN_IDS)[number];

export const DEFAULT_APPEARANCE_MODE: AppearanceMode = 'system';
export const DEFAULT_LIGHT_SKIN: LightSkinId = 'default-light';
export const DEFAULT_DARK_SKIN: DarkSkinId = 'default-dark';

export interface SkinCatalogEntry {
  id: SkinId;
  name: string;
  mode: 'light' | 'dark';
  material: SkinMaterial;
  vibrancy: SkinVibrancy;
  translucency: SkinTranslucency;
  accentHue: number;
  accentChroma: number;
  partner: SkinId;
}

/** Two skins make one theme: its look in light and in dark mode. */
export interface PlainTheme {
  readonly id: string;
  readonly light: LightSkinId;
  readonly dark: DarkSkinId;
}

/** The one table that pairs the skins (the Host has the same one,
 *  storage/app_theme.go; both are checked against the catalog's partners). */
export const PLAIN_THEMES = [
  { id: 'default', light: 'default-light', dark: 'default-dark' },
  { id: 'porcelain', light: 'porcelain', dark: 'basalt' },
  { id: 'wisteria', light: 'wisteria', dark: 'lantern' },
  { id: 'harbor', light: 'harbor', dark: 'tidewater' },
  { id: 'spruce', light: 'spruce', dark: 'fernlight' },
  { id: 'terracotta', light: 'terracotta', dark: 'mulberry' },
] as const satisfies readonly PlainTheme[];

export const SKIN_CATALOG: readonly SkinCatalogEntry[] = [
  {
    id: 'default-light',
    name: 'Default Light',
    mode: 'light',
    material: 'translucent',
    vibrancy: 'under-window',
    translucency: {
      default: true,
      defaultOpacity: 0.62,
      minOpacity: 0.4,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 38,
    accentChroma: 0.15,
    partner: 'default-dark',
  },
  {
    id: 'porcelain',
    name: 'Porcelain',
    mode: 'light',
    material: 'translucent',
    vibrancy: 'under-window',
    translucency: {
      default: true,
      defaultOpacity: 0.55,
      minOpacity: 0.4,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 260,
    accentChroma: 0.18,
    partner: 'basalt',
  },
  {
    id: 'wisteria',
    name: 'Wisteria',
    mode: 'light',
    material: 'translucent',
    vibrancy: 'under-window',
    translucency: {
      default: true,
      defaultOpacity: 0.72,
      minOpacity: 0.4,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 302,
    accentChroma: 0.17,
    partner: 'lantern',
  },
  {
    id: 'harbor',
    name: 'Harbor',
    mode: 'light',
    material: 'opaque',
    vibrancy: 'under-window',
    translucency: {
      default: false,
      defaultOpacity: 0.85,
      minOpacity: 0.8,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 232,
    accentChroma: 0.13,
    partner: 'tidewater',
  },
  {
    id: 'spruce',
    name: 'Spruce',
    mode: 'light',
    material: 'opaque',
    vibrancy: 'under-window',
    translucency: {
      default: false,
      defaultOpacity: 0.85,
      minOpacity: 0.8,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 165,
    accentChroma: 0.105,
    partner: 'fernlight',
  },
  {
    id: 'terracotta',
    name: 'Terracotta',
    mode: 'light',
    material: 'opaque',
    vibrancy: 'under-window',
    translucency: {
      default: false,
      defaultOpacity: 0.9,
      minOpacity: 0.9,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 195,
    accentChroma: 0.09,
    partner: 'mulberry',
  },
  {
    id: 'default-dark',
    name: 'Default Dark',
    mode: 'dark',
    material: 'translucent',
    vibrancy: 'sidebar',
    translucency: {
      default: true,
      defaultOpacity: 0.55,
      minOpacity: 0.4,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 45,
    accentChroma: 0.14,
    partner: 'default-light',
  },
  {
    id: 'basalt',
    name: 'Basalt',
    mode: 'dark',
    material: 'translucent',
    vibrancy: 'sidebar',
    translucency: {
      default: true,
      defaultOpacity: 0.5,
      minOpacity: 0.4,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 245,
    accentChroma: 0.12,
    partner: 'porcelain',
  },
  {
    id: 'lantern',
    name: 'Lantern',
    mode: 'dark',
    material: 'translucent',
    vibrancy: 'sidebar',
    translucency: {
      default: true,
      defaultOpacity: 0.72,
      minOpacity: 0.4,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 75,
    accentChroma: 0.14,
    partner: 'wisteria',
  },
  {
    id: 'tidewater',
    name: 'Tidewater',
    mode: 'dark',
    material: 'opaque',
    vibrancy: 'sidebar',
    translucency: {
      default: false,
      defaultOpacity: 0.85,
      minOpacity: 0.4,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 195,
    accentChroma: 0.11,
    partner: 'harbor',
  },
  {
    id: 'fernlight',
    name: 'Fernlight',
    mode: 'dark',
    material: 'opaque',
    vibrancy: 'sidebar',
    translucency: {
      default: false,
      defaultOpacity: 0.85,
      minOpacity: 0.4,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 145,
    accentChroma: 0.15,
    partner: 'spruce',
  },
  {
    id: 'mulberry',
    name: 'Mulberry',
    mode: 'dark',
    material: 'opaque',
    vibrancy: 'sidebar',
    translucency: {
      default: false,
      defaultOpacity: 0.85,
      minOpacity: 0.4,
      maxOpacity: 0.95,
      step: 0.05,
    },
    accentHue: 8,
    accentChroma: 0.12,
    partner: 'terracotta',
  },
];

const SKIN_CATALOG_BY_ID: ReadonlyMap<string, SkinCatalogEntry> = new Map(
  SKIN_CATALOG.map(entry => [entry.id, entry]),
);

export function lookupSkin(id: unknown): SkinCatalogEntry | undefined {
  return typeof id === 'string' ? SKIN_CATALOG_BY_ID.get(id) : undefined;
}

export function getSkinEntry(id: SkinId): SkinCatalogEntry {
  return SKIN_CATALOG_BY_ID.get(id)!;
}

export function isAppearanceMode(value: unknown): value is AppearanceMode {
  return typeof value === 'string'
    && (APPEARANCE_MODES as readonly string[]).includes(value);
}

export function isSidebarTranslucency(value: unknown): value is SidebarTranslucency {
  return typeof value === 'string'
    && (SIDEBAR_TRANSLUCENCY_VALUES as readonly string[]).includes(value);
}

export function isSkinId(value: unknown): value is SkinId {
  return typeof value === 'string'
    && (SKIN_IDS as readonly string[]).includes(value);
}

export function isLightSkinId(value: unknown): value is LightSkinId {
  return typeof value === 'string'
    && (LIGHT_SKIN_IDS as readonly string[]).includes(value);
}

export function isDarkSkinId(value: unknown): value is DarkSkinId {
  return typeof value === 'string'
    && (DARK_SKIN_IDS as readonly string[]).includes(value);
}

export interface ResolvedSkinFrameState {
  glass: boolean;
  opacity: number;
  vibrancy: SkinVibrancy;
}

/**
 * Resolve effective sidebar translucency state for a skin given optional stored
 * app-wide `sidebar_translucency` and `frame_opacity` preferences (Q22-Q25).
 * Clamping happens only at render time; stored preferences are never rewritten.
 */
export function resolveSkinFrameState(
  skinId: SkinId,
  storedTranslucency?: SidebarTranslucency,
  storedOpacity?: number,
): ResolvedSkinFrameState {
  const entry = getSkinEntry(skinId);
  const effectiveOn = (storedTranslucency ?? (entry.translucency.default ? 'on' : 'off')) === 'on';
  const defaultPct = Math.round(entry.translucency.defaultOpacity * 100);
  const minPct = Math.round(entry.translucency.minOpacity * 100);
  const maxPct = Math.round(entry.translucency.maxOpacity * 100);
  const rawPct = typeof storedOpacity === 'number' && Number.isFinite(storedOpacity)
    ? Math.round(storedOpacity)
    : defaultPct;
  const clamped = Math.min(maxPct, Math.max(minPct, rawPct));
  return {
    glass: effectiveOn,
    opacity: effectiveOn ? clamped : 100,
    vibrancy: effectiveOn ? entry.vibrancy : null,
  };
}
