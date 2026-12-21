export function getLocales() {
  if (typeof navigator !== "undefined") {
    const raw =
      (Array.isArray(navigator.languages) && navigator.languages[0]) ||
      navigator.language ||
      "ko";
    const code = raw.toLowerCase().startsWith("ko") ? "ko" : "en";
    return [{ languageCode: code, languageTag: raw }];
  }
  return [{ languageCode: "ko", languageTag: "ko-KR" }];
}
