export type AppearanceMode = 'light' | 'dark' | 'system';

export const APPEARANCE_MODES = ['light', 'dark', 'system'] as const;

export type SidebarTranslucency = 'on' | 'off';

export const SIDEBAR_TRANSLUCENCY_VALUES = ['on', 'off'] as const;

export type SkinKind = 'solid' | 'gradient';
export type SkinMaterial = 'translucent' | 'opaque' | 'gradient';
export type SkinVibrancy = 'under-window' | 'sidebar' | null;

export const GRADIENT_TRANSLUCENCY_REASON =
  'Gradient skins keep the sidebar opaque so the gradient looks the same on every wallpaper and text stays readable.';

export type SkinTranslucency =
  | {
      readonly adjustable: true;
      readonly locked: false;
      readonly default: boolean;
      readonly defaultOpacity: number;
      readonly minOpacity: number;
      readonly maxOpacity: number;
      readonly step: number;
    }
  | {
      readonly adjustable: false;
      readonly locked: true;
      readonly default: false;
      readonly reason: string;
    };

export const SOLID_LIGHT_SKIN_IDS = [
  'default-light',
  'porcelain',
  'wisteria',
  'harbor',
  'spruce',
  'terracotta',
] as const;

/** Gradient skins added in 0.8.3. The catalog is append-only: SKIN_IDS keeps
 *  the 20 skins of 0.8.2 first, in their 0.8.2 order, then these. */
export const GRADIENT_LIGHT_SKIN_IDS_083 = [
  'peony-mist',
  'apricot-glow',
  'meadow-sky',
  'almond-rose',
  'sky-blush',
  'lagoon-iris',
  'coral-silk',
] as const;

export const GRADIENT_DARK_SKIN_IDS_083 = [
  'indigo-slate',
  'emerald-tide',
  'olive-grove',
  'amber-canopy',
  'chestnut-gold',
] as const;

export const GRADIENT_LIGHT_SKIN_IDS = [
  'opaline',
  'celadon',
  'marmalade',
  'kingfisher',
  ...GRADIENT_LIGHT_SKIN_IDS_083,
] as const;

export const LIGHT_SKIN_IDS = [
  ...SOLID_LIGHT_SKIN_IDS,
  ...GRADIENT_LIGHT_SKIN_IDS,
] as const;

export const SOLID_DARK_SKIN_IDS = [
  'default-dark',
  'basalt',
  'lantern',
  'tidewater',
  'fernlight',
  'mulberry',
] as const;

export const GRADIENT_DARK_SKIN_IDS = [
  'nocturne',
  'abyssal',
  'cinder',
  'moonstone',
  ...GRADIENT_DARK_SKIN_IDS_083,
] as const;

export const DARK_SKIN_IDS = [
  ...SOLID_DARK_SKIN_IDS,
  ...GRADIENT_DARK_SKIN_IDS,
] as const;

export const SOLID_SKIN_IDS = [
  ...SOLID_LIGHT_SKIN_IDS,
  ...SOLID_DARK_SKIN_IDS,
] as const;

export const GRADIENT_SKIN_IDS = [
  ...GRADIENT_LIGHT_SKIN_IDS,
  ...GRADIENT_DARK_SKIN_IDS,
] as const;

export const SKIN_IDS = [
  ...SOLID_LIGHT_SKIN_IDS,
  'opaline',
  'celadon',
  'marmalade',
  'kingfisher',
  ...SOLID_DARK_SKIN_IDS,
  'nocturne',
  'abyssal',
  'cinder',
  'moonstone',
  ...GRADIENT_LIGHT_SKIN_IDS_083,
  ...GRADIENT_DARK_SKIN_IDS_083,
] as const;

export type LightSkinId = (typeof LIGHT_SKIN_IDS)[number];
export type DarkSkinId = (typeof DARK_SKIN_IDS)[number];
export type SolidSkinId = (typeof SOLID_SKIN_IDS)[number];
export type GradientSkinId = (typeof GRADIENT_SKIN_IDS)[number];
export type SkinId = (typeof SKIN_IDS)[number];

export const DEFAULT_APPEARANCE_MODE: AppearanceMode = 'system';
export const DEFAULT_LIGHT_SKIN: LightSkinId = 'default-light';
export const DEFAULT_DARK_SKIN: DarkSkinId = 'default-dark';

export interface SkinCatalogEntry {
  id: SkinId;
  name: string;
  mode: 'light' | 'dark';
  kind: SkinKind;
  material: SkinMaterial;
  vibrancy: SkinVibrancy;
  translucency: SkinTranslucency;
  accentHue: number;
  accentChroma: number;
  partner: SkinId;
}

const GRADIENT_LOCKED_TRANSLUCENCY: SkinTranslucency = {
  adjustable: false,
  locked: true,
  default: false,
  reason: GRADIENT_TRANSLUCENCY_REASON,
};

export const SKIN_CATALOG: readonly SkinCatalogEntry[] = [
  {
    id: 'default-light',
    name: 'Default Light',
    mode: 'light',
    kind: 'solid',
    material: 'translucent',
    vibrancy: 'under-window',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'translucent',
    vibrancy: 'under-window',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'translucent',
    vibrancy: 'under-window',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'opaque',
    vibrancy: 'under-window',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'opaque',
    vibrancy: 'under-window',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'opaque',
    vibrancy: 'under-window',
    translucency: {
      adjustable: true,
      locked: false,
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
    id: 'opaline',
    name: 'Opaline',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 275,
    accentChroma: 0.17,
    partner: 'moonstone',
  },
  {
    id: 'celadon',
    name: 'Celadon',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 172,
    accentChroma: 0.1,
    partner: 'abyssal',
  },
  {
    id: 'marmalade',
    name: 'Marmalade',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 355,
    accentChroma: 0.17,
    partner: 'cinder',
  },
  {
    id: 'kingfisher',
    name: 'Kingfisher',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 50,
    accentChroma: 0.155,
    partner: 'nocturne',
  },
  {
    id: 'default-dark',
    name: 'Default Dark',
    mode: 'dark',
    kind: 'solid',
    material: 'translucent',
    vibrancy: 'sidebar',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'translucent',
    vibrancy: 'sidebar',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'translucent',
    vibrancy: 'sidebar',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'opaque',
    vibrancy: 'sidebar',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'opaque',
    vibrancy: 'sidebar',
    translucency: {
      adjustable: true,
      locked: false,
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
    kind: 'solid',
    material: 'opaque',
    vibrancy: 'sidebar',
    translucency: {
      adjustable: true,
      locked: false,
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
  {
    id: 'nocturne',
    name: 'Nocturne',
    mode: 'dark',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 315,
    accentChroma: 0.12,
    partner: 'kingfisher',
  },
  {
    id: 'abyssal',
    name: 'Abyssal',
    mode: 'dark',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 178,
    accentChroma: 0.12,
    partner: 'celadon',
  },
  {
    id: 'cinder',
    name: 'Cinder',
    mode: 'dark',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 85,
    accentChroma: 0.13,
    partner: 'marmalade',
  },
  {
    id: 'moonstone',
    name: 'Moonstone',
    mode: 'dark',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 265,
    accentChroma: 0.11,
    partner: 'opaline',
  },
  // 0.8.3 gradient light skins
  {
    id: 'peony-mist',
    name: 'Peony Mist',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 330,
    accentChroma: 0.17,
    partner: 'indigo-slate',
  },
  {
    id: 'apricot-glow',
    name: 'Apricot Glow',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 55,
    accentChroma: 0.12,
    partner: 'chestnut-gold',
  },
  {
    id: 'meadow-sky',
    name: 'Meadow Sky',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 268,
    accentChroma: 0.16,
    partner: 'amber-canopy',
  },
  {
    id: 'almond-rose',
    name: 'Almond Rose',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 5,
    accentChroma: 0.13,
    partner: 'olive-grove',
  },
  {
    id: 'sky-blush',
    name: 'Sky Blush',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 240,
    accentChroma: 0.14,
    partner: 'indigo-slate',
  },
  {
    id: 'lagoon-iris',
    name: 'Lagoon Iris',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 305,
    accentChroma: 0.16,
    partner: 'emerald-tide',
  },
  {
    id: 'coral-silk',
    name: 'Coral Silk',
    mode: 'light',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 200,
    accentChroma: 0.1,
    partner: 'chestnut-gold',
  },
  // 0.8.3 gradient dark skins
  {
    id: 'indigo-slate',
    name: 'Indigo Slate',
    mode: 'dark',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 75,
    accentChroma: 0.13,
    partner: 'sky-blush',
  },
  {
    id: 'emerald-tide',
    name: 'Emerald Tide',
    mode: 'dark',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 155,
    accentChroma: 0.14,
    partner: 'lagoon-iris',
  },
  {
    id: 'olive-grove',
    name: 'Olive Grove',
    mode: 'dark',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 125,
    accentChroma: 0.12,
    partner: 'almond-rose',
  },
  {
    id: 'amber-canopy',
    name: 'Amber Canopy',
    mode: 'dark',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 90,
    accentChroma: 0.13,
    partner: 'meadow-sky',
  },
  {
    id: 'chestnut-gold',
    name: 'Chestnut Gold',
    mode: 'dark',
    kind: 'gradient',
    material: 'gradient',
    vibrancy: null,
    translucency: GRADIENT_LOCKED_TRANSLUCENCY,
    accentHue: 55,
    accentChroma: 0.12,
    partner: 'apricot-glow',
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

export function isSolidSkinId(value: unknown): value is SolidSkinId {
  return typeof value === 'string'
    && (SOLID_SKIN_IDS as readonly string[]).includes(value);
}

export function isGradientSkinId(value: unknown): value is GradientSkinId {
  return typeof value === 'string'
    && (GRADIENT_SKIN_IDS as readonly string[]).includes(value);
}

export interface ResolvedSkinFrameState {
  locked: boolean;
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
  if (entry.translucency.locked) {
    return { locked: true, glass: false, opacity: 100, vibrancy: null };
  }
  const effectiveOn = (storedTranslucency ?? (entry.translucency.default ? 'on' : 'off')) === 'on';
  const defaultPct = Math.round(entry.translucency.defaultOpacity * 100);
  const minPct = Math.round(entry.translucency.minOpacity * 100);
  const maxPct = Math.round(entry.translucency.maxOpacity * 100);
  const rawPct = typeof storedOpacity === 'number' && Number.isFinite(storedOpacity)
    ? Math.round(storedOpacity)
    : defaultPct;
  const clamped = Math.min(maxPct, Math.max(minPct, rawPct));
  return {
    locked: false,
    glass: effectiveOn,
    opacity: effectiveOn ? clamped : 100,
    vibrancy: effectiveOn ? entry.vibrancy : null,
  };
}
