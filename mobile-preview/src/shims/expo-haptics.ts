export const ImpactFeedbackStyle = {
  Light: "Light",
  Medium: "Medium",
  Heavy: "Heavy",
} as const;

export async function impactAsync(_style?: string): Promise<void> {}
export async function selectionAsync(): Promise<void> {}
export async function notificationAsync(_type?: string): Promise<void> {}
