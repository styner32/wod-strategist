export async function requestPermissionsAsync() {
  return { status: "denied" };
}
export async function saveToLibraryAsync() {
  throw new Error("Gallery saving is disabled in preview mode");
}
