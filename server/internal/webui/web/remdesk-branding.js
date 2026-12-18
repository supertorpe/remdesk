/*
 * remdesk branding overlay.
 * First-party remdesk asset — NOT part of the vendored noVNC tree.
 * Injected into vnc.html by webui.transformVncHTML; served alongside it.
 *
 * 1. Belt-and-braces tab title (the server already rewrites <title>).
 * 2. Rewrites the stock "Connected (unencrypted) to ..." status to
 *    "Connected (secure via SSH tunnel) to ...". The traffic rides the
 *    SSH tunnel; the stock parenthetical reads as a security warning.
 *    English only by design: noVNC localizes the string via
 *    navigator.language and other locales keep the stock wording
 *    (spec: docs/superpowers/specs/2026-12-18-web-entry-branding-design.md).
 *
 * DOM contract: ui.js showStatus() assigns statusElem.textContent, which
 * replaces the div's children with a single text node — hence watching
 * both addedNodes and characterData on #noVNC_status.
 */
(function () {
    "use strict";

    document.title = "remdesk";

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