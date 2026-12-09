// analyze.js — File selection + read-only analysis flow.
//
// Wires the "Open…" and "Analyze" buttons in the top bar. Selecting a file
// reveals and enables Analyze (Analyze/Compress are hidden until then); a
// successful analysis populates state.analysis and enables
// Compress. All Go calls go through api.js.

import { state } from './state.js';
import { apiSelectPptxFile, apiAnalyzePptx } from './api.js';
import { showToast } from './components.js';
import { setOptionsEnabled, syncConfigSections } from './options.js';
import { renderAnalysis } from './tabs.js';
import { isFolderMode, onFolderSelect, onFolderScan, syncActionButtons } from './batch.js';

/** Wire up the file picker and Analyze button. Called once on init. */
export function initAnalyze() {
  const selectBtn = document.getElementById('select-btn');
  const analyzeBtn = document.getElementById('analyze-btn');

  if (selectBtn) selectBtn.addEventListener('click', onSelectFile);
  if (analyzeBtn) analyzeBtn.addEventListener('click', onAnalyze);
}

/** Open the native .pptx picker and store the chosen path. */
async function onSelectFile() {
  // Folder mode uses the directory picker instead (handled by batch.js).
  if (isFolderMode()) return onFolderSelect();
  try {
    const path = await apiSelectPptxFile();
    if (!path) return; // user cancelled
    state.pptxPath = path;
    document.getElementById('pptx-path').value = path;
    document.getElementById('analyze-btn').disabled = false;
    // A new file invalidates any prior analysis.
    document.getElementById('compress-btn').disabled = true;
    state.analysis = null;
    // A file is now selected: reveal Analyze/Compress (hidden until now), and
    // fall back to the no-analysis configuration sections.
    syncActionButtons();
    syncConfigSections();
  } catch (e) {
    showToast('Could not open file: ' + e, 'error');
  }
}

/** Run analysis on the selected file and render the table. */
async function onAnalyze() {
  // Folder mode scans the directory instead (handled by batch.js).
  if (isFolderMode()) return onFolderScan();
  if (!state.pptxPath) return;
  try {
    // TODO: show a loading state while the backend inventories the archive.
    const result = await apiAnalyzePptx(state.pptxPath);
    if (result && result.error) {
      showToast(result.error, 'error');
      return;
    }
    state.analysis = result;
    setOptionsEnabled(true); // Options panel becomes usable after analysis.
    // Render the composition breakdown + Images/Videos/Fonts tabs. This runs
    // AFTER the blanket enable so per-category controls (video, fonts) can set
    // their own enabled state on top.
    renderAnalysis(result);
    document.getElementById('compress-btn').disabled = false;
  } catch (e) {
    showToast('Analysis failed: ' + e, 'error');
  }
}
