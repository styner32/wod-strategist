import * as RNW from "react-native-web";
import { showPreviewAlert, showPreviewToast, type PreviewAlertButton } from "./previewFeedback";

export * from "react-native-web";

export const Alert = {
  alert: (title: string, message?: string, buttons?: PreviewAlertButton[]) => {
    showPreviewAlert(title, message, buttons);
  },
};

export const Share = {
  sharedAction: "sharedAction",
  dismissedAction: "dismissedAction",
  share: async (content: { message?: string; title?: string; url?: string }) => {
    const text = [content.title, content.message, content.url]
      .filter(Boolean)
      .join("\n");
    try {
      if (typeof navigator !== "undefined" && navigator.clipboard && text) {
        await navigator.clipboard.writeText(text);
        showPreviewToast("Copied to clipboard (preview mode)");
      } else {
        showPreviewToast("Share is read-only in preview mode");
      }
    } catch {
      showPreviewToast("Share is read-only in preview mode");
    }
    return { action: "sharedAction" };
  },
};

export default {
  ...RNW,
  Alert,
  Share,
};
