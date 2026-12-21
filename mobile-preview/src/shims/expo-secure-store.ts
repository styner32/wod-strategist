const memoryStore = new Map<string, string>();
const BLOCKED_KEYS = new Set(["auth_token", "auth_user_id"]);

export async function getItemAsync(key: string): Promise<string | null> {
  if (BLOCKED_KEYS.has(key)) return null;
  try {
    if (typeof window !== "undefined" && window.sessionStorage) {
      return window.sessionStorage.getItem(key);
    }
  } catch {
    // Fallback to in-memory store
  }
  return memoryStore.get(key) ?? null;
}

export async function setItemAsync(key: string, value: string): Promise<void> {
  if (BLOCKED_KEYS.has(key)) return;
  try {
    if (typeof window !== "undefined" && window.sessionStorage) {
      window.sessionStorage.setItem(key, value);
      return;
    }
  } catch {
    // Fallback to in-memory store
  }
  memoryStore.set(key, value);
}

export async function deleteItemAsync(key: string): Promise<void> {
  if (BLOCKED_KEYS.has(key)) return;
  try {
    if (typeof window !== "undefined" && window.sessionStorage) {
      window.sessionStorage.removeItem(key);
      return;
    }
  } catch {
    // Fallback to in-memory store
  }
  memoryStore.delete(key);
}
