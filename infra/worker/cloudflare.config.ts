import { bindings, defineConfig, triggers } from "cf/config";

export default defineConfig({
	worker: {
		name: "formbuddy-api-proxy",
		compatibilityDate: "2024-01-01",
		entrypoint: "index.js",
		triggers: [
			triggers.fetch({
				pattern: "formbuddy.fit/api/*",
				zone: "formbuddy.fit",
			}),
			triggers.fetch({
				pattern: "formbuddy.fit/mobile-preview",
				zone: "formbuddy.fit",
			}),
			triggers.fetch({
				pattern: "formbuddy.fit/mobile-preview/*",
				zone: "formbuddy.fit",
			}),
		],
		env: {
			PREVIEW_AUTH_USER: bindings.secret(),
			PREVIEW_AUTH_PASS: bindings.secret(),
			PREVIEW_COOKIE_SECRET: bindings.secret(),
			PREVIEW_PROFILE_ID: bindings.secret(),
			PREVIEW_API_USER: bindings.secret(),
			PREVIEW_API_PASS: bindings.secret(),
		},
	},
});
