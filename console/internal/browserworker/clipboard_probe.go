package browserworker

// ReadOnlySelectionProbeJS is the compile-time fixed, auditable, zero-parameter
// JavaScript function run inside a CDP isolated world for M2 user-triggered plain-text copy (§8).
//
// Security guarantees:
//   - Never accepts external script, expression, or selector arguments.
//   - Refuses password inputs, hidden inputs, and cross-origin iframe focus.
//   - Refuses returning an entire field when there is no active selection range.
//   - Enforces the 16 KiB plain-text ceiling inside the probe as well as in Go.
const ReadOnlySelectionProbeJS = `(function() {
  var MAX_CHARS = 16384;
  var el = document.activeElement;
  if (el) {
    var tag = (el.tagName || '').toUpperCase();
    if (tag === 'IFRAME' || tag === 'FRAME') {
      return { ok: false, reason: 'cross_frame_focus' };
    }
    if (tag === 'INPUT') {
      var tp = (el.type || 'text').toLowerCase();
      if (tp === 'password' || tp === 'hidden') {
        return { ok: false, reason: 'sensitive_input' };
      }
      if (typeof el.selectionStart === 'number' && typeof el.selectionEnd === 'number') {
        if (el.selectionEnd <= el.selectionStart) {
          return { ok: false, reason: 'empty_selection' };
        }
        var selected = String(el.value || '').slice(el.selectionStart, el.selectionEnd);
        if (selected.length > MAX_CHARS) {
          return { ok: false, reason: 'too_large' };
        }
        return { ok: true, text: selected };
      }
      return { ok: false, reason: 'unsupported_input' };
    }
    if (tag === 'TEXTAREA') {
      if (typeof el.selectionStart === 'number' && typeof el.selectionEnd === 'number') {
        if (el.selectionEnd <= el.selectionStart) {
          return { ok: false, reason: 'empty_selection' };
        }
        var taSelected = String(el.value || '').slice(el.selectionStart, el.selectionEnd);
        if (taSelected.length > MAX_CHARS) {
          return { ok: false, reason: 'too_large' };
        }
        return { ok: true, text: taSelected };
      }
    }
  }
  var sel = window.getSelection ? window.getSelection() : null;
  if (!sel || sel.isCollapsed) {
    return { ok: false, reason: 'empty_selection' };
  }
  var text = String(sel.toString() || '');
  if (!text) {
    return { ok: false, reason: 'empty_selection' };
  }
  if (text.length > MAX_CHARS) {
    return { ok: false, reason: 'too_large' };
  }
  return { ok: true, text: text };
})()`
