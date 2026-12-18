/*
 * remdesk branding overlay.
 * First-party remdesk asset — NOT part of the vendored noVNC tree.
 * Injected into vnc.html by webui.transformVncHTML; served alongside it.
 *
 * 1. Tab title: the server rewrites <title> once, but stock ui.js overwrites
 *    document.title again on connect ("<name> - noVNC") and on disconnect
 *    ("noVNC"), so a MutationObserver on <title> restores "remdesk" whenever
 *    it differs. The inequality guard keeps the restore convergent: an
 *    equal-value write is never performed, so the observer is not fed by its
 *    own mutations.
 * 2. Rewrites the stock "Connected (unencrypted) to ..." status to
 *    "Connected (secure via SSH tunnel) to ...". The traffic rides the
 *    SSH tunnel; the stock parenthetical reads as a security warning.
 *    English only by design: noVNC localizes the string via
 *    navigator.language and other locales keep the stock wording
 *    (spec: docs/superpowers/specs/2026-12-18-web-entry-branding-design.md).
 *
 * DOM contract: ui.js showStatus() assigns statusElem.textContent, which
 * replaces the div's children with a single text node — hence watching
 * both addedNodes and characterData on #noVNC_status, plus a one-time sweep
 * of whatever the div already contains at attach.
 */
(function () {
    "use strict";

    function restoreTitle() {
        if (document.title !== "remdesk") {
            document.title = "remdesk";
        }
    }
    restoreTitle();

    var titleEl = document.querySelector("title");
    if (titleEl) {
        var titleObserver = new MutationObserver(restoreTitle);
        titleObserver.observe(titleEl, { childList: true, characterData: true, subtree: true });
    }

    var status = document.getElementById("noVNC_status");
    if (!status) {
        return;
    }

    function rewrite(node) {
        if (node.nodeType === Node.TEXT_NODE &&
            node.nodeValue.indexOf("(unencrypted)") !== -1) {
            node.nodeValue = node.nodeValue
                .split("(unencrypted)").join("(secure via SSH tunnel)");
        }
    }

    // Sweep nodes that may already be present at attach time.
    status.childNodes.forEach(rewrite);

    var observer = new MutationObserver(function (mutations) {
        for (var i = 0; i < mutations.length; i++) {
            var m = mutations[i];
            if (m.type === "characterData") {
                rewrite(m.target);
            }
            m.addedNodes.forEach(rewrite);
        }
    });
    observer.observe(status, { childList: true, characterData: true, subtree: true });
})();