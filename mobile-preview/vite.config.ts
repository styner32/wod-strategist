import path from "node:path";
import { createRequire } from "node:module";
import react from "../web/node_modules/@vitejs/plugin-react/dist/index.js";

const previewRoot = path.resolve(__dirname);
const repoRoot = path.resolve(__dirname, "..");
const shimsDir = path.resolve(previewRoot, "src/shims");
const rootNodeModules = path.resolve(repoRoot, "node_modules");
const requireFromRoot = createRequire(path.join(repoRoot, "package.json"));

const absOverrides = new Map<string, string>([
  [
    path.resolve(repoRoot, "components/ui/icon-symbol.tsx"),
    path.resolve(shimsDir, "icon-symbol.tsx"),
  ],
  [
    path.resolve(repoRoot, "features/environment/EnvironmentCard.tsx"),
    path.resolve(shimsDir, "EnvironmentCard.tsx"),
  ],
  [
    path.resolve(repoRoot, "features/health/HomeBleHeartRateCard.tsx"),
    path.resolve(shimsDir, "HomeBleHeartRateCard.tsx"),
  ],
  [
    path.resolve(repoRoot, "features/video/OriginalVideosPending.tsx"),
    path.resolve(shimsDir, "OriginalVideosPending.tsx"),
  ],
  [
    path.resolve(repoRoot, "features/debug/storageScanner.ts"),
    path.resolve(shimsDir, "storageScanner.ts"),
  ],
  [
    path.resolve(repoRoot, "features/video/videoCacheManager.ts"),
    path.resolve(shimsDir, "videoCacheManager.ts"),
  ],
  [
    path.resolve(repoRoot, "store/useVideoQueue.ts"),
    path.resolve(shimsDir, "useVideoQueue.ts"),
  ],
]);

function normalizeCandidatePaths(resolved: string): string[] {
  const candidates = [resolved];
  if (!path.extname(resolved)) {
    candidates.push(
      `${resolved}.tsx`,
      `${resolved}.ts`,
      `${resolved}.jsx`,
      `${resolved}.js`,
      path.join(resolved, "index.tsx"),
      path.join(resolved, "index.ts"),
    );
  }
  return candidates;
}

function mobilePreviewShimPlugin() {
  return {
    name: "mobile-preview-shim-plugin",
    enforce: "pre" as const,
    async resolveId(source: string, importer: string | undefined, options: any) {
      if (importer && importer.startsWith(shimsDir)) {
        // Avoid intercepting imports from shims back to real packages
        if (source === "react-native-web") {
          return path.resolve(rootNodeModules, "react-native-web/dist/index.js");
        }
        return null;
      }

      if (source.startsWith(".") && importer) {
        const cleanSource = source.split("?")[0];
        const absBase = path.resolve(path.dirname(importer), cleanSource);
        for (const candidate of normalizeCandidatePaths(absBase)) {
          const hit = absOverrides.get(candidate);
          if (hit) return hit;
        }
      }

      if (path.isAbsolute(source)) {
        const cleanSource = source.split("?")[0];
        for (const candidate of normalizeCandidatePaths(cleanSource)) {
          const hit = absOverrides.get(candidate);
          if (hit) return hit;
        }
      }

      if (source.startsWith("@/")) {
        const cleanSource = source.slice(2).split("?")[0];
        const absBase = path.resolve(repoRoot, cleanSource);
        for (const candidate of normalizeCandidatePaths(absBase)) {
          const hit = absOverrides.get(candidate);
          if (hit) return hit;
        }
      }

      return null;
    },
  };
}

function resolveRootPkg(pkg: string): string {
  return requireFromRoot.resolve(pkg);
}

export default ({ mode }: { mode: string }) => ({
  root: previewRoot,
  base: "/mobile-preview/",
  plugins: [mobilePreviewShimPlugin(), react()],
  define: {
    "process.env.EXPO_PUBLIC_API_URL": JSON.stringify("/mobile-preview/api"),
    "process.env.NODE_ENV": JSON.stringify(
      mode === "development" ? "development" : "production",
    ),
    __DEV__: JSON.stringify(mode === "development"),
    global: "globalThis",
  },
  resolve: {
    extensions: [
      ".web.tsx",
      ".web.ts",
      ".web.js",
      ".tsx",
      ".ts",
      ".jsx",
      ".js",
      ".json",
    ],
    dedupe: ["react", "react-dom", "zustand"],
    alias: [
      { find: "@", replacement: repoRoot },
      {
        find: /^react$/,
        replacement: path.resolve(rootNodeModules, "react/index.js"),
      },
      {
        find: /^react\/jsx-runtime$/,
        replacement: path.resolve(rootNodeModules, "react/jsx-runtime.js"),
      },
      {
        find: /^react\/jsx-dev-runtime$/,
        replacement: path.resolve(rootNodeModules, "react/jsx-dev-runtime.js"),
      },
      {
        find: /^react-dom$/,
        replacement: path.resolve(rootNodeModules, "react-dom/index.js"),
      },
      {
        find: /^react-dom\/client$/,
        replacement: path.resolve(rootNodeModules, "react-dom/client.js"),
      },
      {
        find: /^react-native$/,
        replacement: path.resolve(shimsDir, "react-native.ts"),
      },
      {
        find: /^react-native-web$/,
        replacement: path.resolve(rootNodeModules, "react-native-web/dist/index.js"),
      },
      {
        find: /^zustand$/,
        replacement: resolveRootPkg("zustand"),
      },
      {
        find: /^zustand\/shallow$/,
        replacement: resolveRootPkg("zustand/shallow"),
      },
      {
        find: /^i18n-js$/,
        replacement: resolveRootPkg("i18n-js"),
      },
      {
        find: /^ulid$/,
        replacement: resolveRootPkg("ulid"),
      },
      {
        find: /^expo-router\/react-navigation$/,
        replacement: path.resolve(shimsDir, "expo-router-navigation.ts"),
      },
      {
        find: /^expo-router$/,
        replacement: path.resolve(shimsDir, "expo-router.tsx"),
      },
      {
        find: /^expo-status-bar$/,
        replacement: path.resolve(shimsDir, "expo-status-bar.tsx"),
      },
      {
        find: /^expo-secure-store$/,
        replacement: path.resolve(shimsDir, "expo-secure-store.ts"),
      },
      {
        find: /^expo-file-system\/legacy$/,
        replacement: path.resolve(shimsDir, "expo-file-system.ts"),
      },
      {
        find: /^expo-file-system$/,
        replacement: path.resolve(shimsDir, "expo-file-system.ts"),
      },
      {
        find: /^expo-media-library\/legacy$/,
        replacement: path.resolve(shimsDir, "expo-media-library.ts"),
      },
      {
        find: /^expo-media-library$/,
        replacement: path.resolve(shimsDir, "expo-media-library.ts"),
      },
      {
        find: /^expo-haptics$/,
        replacement: path.resolve(shimsDir, "expo-haptics.ts"),
      },
      {
        find: /^expo-localization$/,
        replacement: path.resolve(shimsDir, "expo-localization.ts"),
      },
      {
        find: /^expo-constants$/,
        replacement: path.resolve(shimsDir, "expo-constants.ts"),
      },
      {
        find: /^expo-image$/,
        replacement: path.resolve(shimsDir, "expo-image.tsx"),
      },
      {
        find: /^expo-video$/,
        replacement: path.resolve(shimsDir, "expo-video.tsx"),
      },
      {
        find: /^expo-symbols$/,
        replacement: path.resolve(shimsDir, "expo-symbols.ts"),
      },
      {
        find: /^react-native-safe-area-context$/,
        replacement: path.resolve(shimsDir, "safe-area-context.tsx"),
      },
      {
        find: /^react-native-compressor$/,
        replacement: path.resolve(shimsDir, "noop.ts"),
      },
      {
        find: /^react-native-ble-plx$/,
        replacement: path.resolve(shimsDir, "noop.ts"),
      },
    ],
  },
  build: {
    outDir: path.resolve(previewRoot, "dist"),
    emptyOutDir: true,
    sourcemap: false,
  },
});
