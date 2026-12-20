export const SELECTED_PROFILE_STORAGE_KEY = "wod.selectedProfileId";

export function readSelectedProfileId(
  storage: Pick<Storage, "getItem"> | undefined = globalThis.localStorage,
): number | null {
  try {
    const raw = storage?.getItem(SELECTED_PROFILE_STORAGE_KEY);
    if (!raw) return null;
    const parsed = Number(raw);
    return Number.isInteger(parsed) && parsed > 0 ? parsed : null;
  } catch {
    return null;
  }
}

export function writeSelectedProfileId(
  profileId: number | null,
  storage: Pick<Storage, "setItem" | "removeItem"> | undefined = globalThis.localStorage,
): void {
  try {
    if (profileId != null && Number.isInteger(profileId) && profileId > 0) {
      storage?.setItem(SELECTED_PROFILE_STORAGE_KEY, String(profileId));
    } else {
      storage?.removeItem(SELECTED_PROFILE_STORAGE_KEY);
    }
  } catch {
    // Preference persistence is best-effort.
  }
}

export function resolveSelectedProfileId(
  profiles: readonly { id: number }[],
  explicitId?: number | null,
  storage: Pick<Storage, "getItem"> | undefined = globalThis.localStorage,
): number | null {
  if (explicitId != null && profiles.some((profile) => profile.id === explicitId)) {
    return explicitId;
  }
  const storedId = readSelectedProfileId(storage);
  if (storedId != null && profiles.some((profile) => profile.id === storedId)) {
    return storedId;
  }
  return profiles[0]?.id ?? null;
}
