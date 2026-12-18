export const MINI_PLAYER_STORAGE_KEY = "wod.miniPlayer";

export function readMiniPlayerPreference(
  storage: Pick<Storage, "getItem"> | undefined = globalThis.localStorage,
): boolean {
  try {
    return storage?.getItem(MINI_PLAYER_STORAGE_KEY) !== "off";
  } catch {
    return true;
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
