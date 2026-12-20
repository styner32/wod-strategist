import { handleMobilePreview } from "./mobile-preview.js";

export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    if (
      url.pathname === "/mobile-preview" ||
      url.pathname.startsWith("/mobile-preview/")
    ) {
      return handleMobilePreview(request, env);
    }

    url.hostname = "wod-strategist-api-dev-620752272029.asia-northeast3.run.app";
    url.port = "";

    const newRequest = new Request(url.toString(), {
      method: request.method,
      headers: request.headers,
      body: request.body,
      redirect: "follow",
    });

    return fetch(newRequest);
  },
};
