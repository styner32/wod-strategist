import { useEffect, useState } from "react";
import { fetchLegacyProcessingEnabled } from "./api";

export function useLegacyProcessing(check = true) {
  const [enabled, setEnabled] = useState<boolean>();

  useEffect(() => {
    if (!check) return;
    let active = true;
    fetchLegacyProcessingEnabled()
      .then(value => { if (active) setEnabled(value); })
      .catch(() => { if (active) setEnabled(false); });
    return () => { active = false; };
  }, [check]);

  return enabled;
}
