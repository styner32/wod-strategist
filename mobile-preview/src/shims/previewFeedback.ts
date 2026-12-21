export interface PreviewAlertButton {
  text?: string;
  style?: "default" | "cancel" | "destructive";
  onPress?: () => void;
}

export interface PreviewAlertRequest {
  id: number;
  title: string;
  message?: string;
  buttons: PreviewAlertButton[];
}

export interface PreviewToastRequest {
  id: number;
  message: string;
}

type Listener = () => void;

let nextId = 1;
let currentAlert: PreviewAlertRequest | null = null;
let currentToast: PreviewToastRequest | null = null;
let toastTimer: ReturnType<typeof setTimeout> | null = null;
const listeners = new Set<Listener>();

function emit() {
  for (const listener of listeners) listener();
}

export function subscribePreviewFeedback(listener: Listener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

export function getPreviewAlert(): PreviewAlertRequest | null {
  return currentAlert;
}

export function getPreviewToast(): PreviewToastRequest | null {
  return currentToast;
}

export function showPreviewToast(message: string, durationMs = 2800): void {
  if (toastTimer) clearTimeout(toastTimer);
  currentToast = { id: nextId++, message };
  emit();
  toastTimer = setTimeout(() => {
    currentToast = null;
    emit();
  }, durationMs);
}

export function dismissPreviewToast(): void {
  if (toastTimer) clearTimeout(toastTimer);
  currentToast = null;
  emit();
}

export function showPreviewAlert(
  title: string,
  message?: string,
  buttons?: PreviewAlertButton[],
): void {
  const normalized: PreviewAlertButton[] =
    buttons && buttons.length > 0 ? buttons : [{ text: "OK" }];
  currentAlert = {
    id: nextId++,
    title,
    message,
    buttons: normalized,
  };
  emit();
}

export function dismissPreviewAlert(button?: PreviewAlertButton): void {
  currentAlert = null;
  emit();
  button?.onPress?.();
}
