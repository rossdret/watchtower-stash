// Passed by the human-facing edit, artwork and marker controls. Background
// tasks and other API clients keep their ordinary mutation context.
export const manualEditorial = {
  headers: { "X-WatchTower-Editorial-Intent": "manual" },
};
