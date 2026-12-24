/**
 * Host-authoritative Proxy Catalog list projection.
 * Catalog bytes never decide actions; Host computes them after
 * signature/cache/install validation.
 */

export type CatalogCompatibilityState =
  | 'compatible'
  | 'requires_app_update'
  | 'requires_proxy_update'
  | 'invalid';

export type CatalogInstallationState =
  | 'not_installed'
  | 'installed'
  | 'invalid'
  | 'quarantined';

export type CatalogRuntimeState =
  | 'not_required'
  | 'setup_required'
  | 'ready'
  | 'unverified'
  | 'invalid';

export type CatalogProxyAction =
  | 'install_runtime'
  | 'install_proxy'
  | 'update_proxy'
  | 'rollback_proxy'
  | 'open_setup'
  | 'select_runtime'
  | 'create_agent';

export interface ProxyCatalogItem {
  localizations?: Partial<Record<'en' | 'zh-CN', {
    displayName: string;
    tagline: string;
    documentation: ProxyCatalogItem['documentation'];
  }>>;
  pluginId: string;
  displayName: string;
  tagline: string;
  logo: { light: string; dark: string };
  documentation: {
    overview: string;
    setup: string;
    usage: string;
    troubleshooting: string;
  };
  compatibility: {
    state: CatalogCompatibilityState;
    hostVersions: string[];
    protocolRange: string;
    reason: string | null;
  };
  installation: {
    state: CatalogInstallationState;
    installedVersion: string | null;
    latestVersion: string | null;
    updateAvailable: boolean;
    source: 'gian-official' | 'giandev' | null;
    /** The active version ships with the app and cannot be uninstalled. */
    bundled?: boolean;
    /** When the installed Proxy version was first published, read from the
     *  signed Catalog's release history (ISO-8601 UTC). People see this day
     *  ("updated Dec 7") instead of the Proxy's own version number. */
    installedReleasedAt?: string | null;
    /** When the Catalog's latest Proxy version was first published. */
    latestReleasedAt?: string | null;
    /** The CLI version the latest Proxy installs with (its certified
     *  Runtime combination); null when it has no managed CLI. */
    latestRuntimeVersion?: string | null;
  };
  runtime: {
    state: CatalogRuntimeState;
    displayName: string | null;
    path?: string | null;
    version?: string | null;
    readinessIssue?: { code: string; message: string; repairable: boolean };
  };
  availableActions: CatalogProxyAction[];
}

export interface ProxyCatalogSourceState {
  id: string | null;
  sequence: number | null;
  state: 'empty' | 'ready' | 'stale' | 'error';
  error: { code: string; message: string } | null;
}

export interface ProxyCatalogList {
  source: ProxyCatalogSourceState;
  items: ProxyCatalogItem[];
}

/**
 * The day a Proxy update was published, in local time: "Dec 7" this year,
 * "Dec 7, 2025" otherwise. Null for a missing or invalid time. Integrations
 * show this next to their CLI version; the Proxy version stays internal.
 */
export function releaseDayLabel(iso: string | null | undefined, now: Date = new Date()): string | null {
  if (!iso) return null;
  const time = Date.parse(iso);
  if (Number.isNaN(time)) return null;
  const date = new Date(time);
  return date.toLocaleDateString('en-US', date.getFullYear() === now.getFullYear()
    ? { month: 'short', day: 'numeric' }
    : { month: 'short', day: 'numeric', year: 'numeric' });
}
