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
  var MAX_BYTES = 16384;
  function utf8Len(str) {
    if (typeof TextEncoder === 'function') {
      return new TextEncoder().encode(str).length;
    }
    return str.length * 3;
  }
  if (!document.hasFocus || !document.hasFocus()) {
    return { ok: false, reason: 'unfocused_document' };
  }
  var el = document.activeElement;
  while (el && el.shadowRoot && el.shadowRoot.activeElement && el.shadowRoot.activeElement !== el) {
    el = el.shadowRoot.activeElement;
  }
  if (el) {
    var tag = (el.tagName || '').toUpperCase();
    if (tag === 'IFRAME' || tag === 'FRAME' || tag === 'OBJECT' || tag === 'EMBED') {
      return { ok: false, reason: 'cross_frame_focus' };
    }
    if (tag === 'INPUT') {
      var tp = (el.type || 'text').toLowerCase();
      if (tp === 'password' || tp === 'hidden') {
        return { ok: false, reason: 'sensitive_input' };
      }
      if (tp !== 'text' && tp !== 'search' && tp !== 'url' && tp !== 'tel') {
        return { ok: false, reason: 'unsupported_input' };
      }
      if (typeof el.selectionStart === 'number' && typeof el.selectionEnd === 'number') {
        if (el.selectionEnd <= el.selectionStart) {
          return { ok: false, reason: 'empty_selection' };
        }
        var selected = String(el.value || '').slice(el.selectionStart, el.selectionEnd);
        if (utf8Len(selected) > MAX_BYTES) {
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
        if (utf8Len(taSelected) > MAX_BYTES) {
          return { ok: false, reason: 'too_large' };
        }
        return { ok: true, text: taSelected };
      }
      return { ok: false, reason: 'unsupported_input' };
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
  if (utf8Len(text) > MAX_BYTES) {
    return { ok: false, reason: 'too_large' };
  }
  return { ok: true, text: text };
})()`

// PasteTargetProbeJS is the compile-time fixed, auditable, zero-parameter
// JavaScript function run inside the same CDP isolated world before IPCPaste.
// It only classifies the current focus target; it never reads page content,
// clipboard text, keystrokes, or client-supplied script.
const PasteTargetProbeJS = `(function() {
  if (!document.hasFocus || !document.hasFocus()) {
    return { ok: false, reason: 'unfocused_document' };
  }
  var el = document.activeElement;
  while (el && el.shadowRoot && el.shadowRoot.activeElement && el.shadowRoot.activeElement !== el) {
    el = el.shadowRoot.activeElement;
  }
  if (!el) {
    return { ok: false, reason: 'no_editable_focus' };
  }
  var tag = (el.tagName || '').toUpperCase();
  if (tag === 'IFRAME' || tag === 'FRAME' || tag === 'OBJECT' || tag === 'EMBED') {
    return { ok: false, reason: 'cross_frame_focus' };
  }
  if (el.disabled || el.readOnly) {
    return { ok: false, reason: 'readonly_focus' };
  }
  if (tag === 'TEXTAREA') {
    return { ok: true };
  }
  if (tag === 'INPUT') {
    var tp = (el.type || 'text').toLowerCase();
    if (tp === 'text' || tp === 'search' || tp === 'url' || tp === 'tel' ||
        tp === 'email' || tp === 'password' || tp === 'number') {
      return { ok: true };
    }
    return { ok: false, reason: 'unsupported_input' };
  }
  if (el.isContentEditable) {
    return { ok: true };
  }
  return { ok: false, reason: 'no_editable_focus' };
})()`
