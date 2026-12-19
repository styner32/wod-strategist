export const MINI_PLAYER_STORAGE_KEY = "wod.miniPlayer";

export function isMobileViewport(): boolean {
  try {
    if (
      typeof window !== "undefined" &&
      typeof window.matchMedia === "function"
    ) {
      return window.matchMedia("(max-width: 1023px)").matches;
    }
  } catch {
    // Ignore matchMedia errors in restricted environments.
  }
  return false;
}

export function readMiniPlayerPreference(
  storage: Pick<Storage, "getItem"> | undefined = globalThis.localStorage,
  defaultEnabled = !isMobileViewport(),
): boolean {
  try {
    const saved = storage?.getItem(MINI_PLAYER_STORAGE_KEY);
    if (saved === "on") return true;
    if (saved === "off") return false;
    return defaultEnabled;
  } catch {
    return defaultEnabled;
  }
}

export function writeMiniPlayerPreference(
  enabled: boolean,
  storage: Pick<Storage, "setItem"> | undefined = globalThis.localStorage,
): void {
  try {
    storage?.setItem(MINI_PLAYER_STORAGE_KEY, enabled ? "on" : "off");
  } catch {
    // Preference persistence is best-effort.
  }
}
