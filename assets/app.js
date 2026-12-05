(function () {
  "use strict";

  function isEditable(el) {
    if (!el) return false;
    var tag = el.tagName;
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || el.isContentEditable;
  }

  function getQueueCards() {
    return Array.from(document.querySelectorAll(".queue-card"));
  }

  function focusCard(index) {
    var cards = getQueueCards();
    if (cards.length === 0) return;
    if (index < 0) index = 0;
    if (index >= cards.length) index = cards.length - 1;
    cards.forEach(function (c, i) {
      c.classList.toggle("is-focused", i === index);
    });
    cards[index].scrollIntoView({ block: "nearest" });
  }

  function focusedIndex() {
    var cards = getQueueCards();
    for (var i = 0; i < cards.length; i++) {
      if (cards[i].classList.contains("is-focused")) return i;
    }
    return cards.length > 0 ? 0 : -1;
  }

  // Lightbox preview modal
  function openLightbox(kind, src, title, sourceUrl) {
    var modal = document.getElementById("sift-lightbox");
    var body = document.getElementById("sift-lightbox-body");
    var heading = document.getElementById("sift-lightbox-title");
    var link = document.getElementById("sift-lightbox-link");
    if (!modal || !body) return;

    body.innerHTML = "";
    if (heading) heading.textContent = title || "Preview";
    if (link) {
      if (sourceUrl) {
        link.href = sourceUrl;
        link.classList.remove("hidden");
      } else {
        link.classList.add("hidden");
      }
    }

    if (kind === "video") {
      var video = document.createElement("video");
      video.src = src;
      video.controls = true;
      video.autoplay = true;
      video.className = "max-h-[80vh] max-w-full bg-black";
      body.appendChild(video);
    } else {
      var img = document.createElement("img");
      img.src = src;
      img.alt = title || "";
      img.className = "max-h-[80vh] max-w-full object-contain";
      body.appendChild(img);
    }
    modal.classList.remove("hidden");
    modal.classList.add("flex");
  }

  function closeLightbox() {
    var modal = document.getElementById("sift-lightbox");
    var body = document.getElementById("sift-lightbox-body");
    if (!modal) return;
    if (body) body.innerHTML = "";
    modal.classList.add("hidden");
    modal.classList.remove("flex");
  }

  document.addEventListener("click", function (ev) {
    var trigger = ev.target.closest("[data-preview-src]");
    if (trigger) {
      ev.preventDefault();
      openLightbox(
        trigger.getAttribute("data-preview-kind") || "image",
        trigger.getAttribute("data-preview-src"),
        trigger.getAttribute("data-preview-title") || "",
        trigger.getAttribute("data-preview-url") || ""
      );
      return;
    }

    if (ev.target.closest("[data-lightbox-close]") || ev.target.id === "sift-lightbox") {
      closeLightbox();
      return;
    }

    var copyBtn = ev.target.closest("[data-copy-text]");
    if (copyBtn && navigator.clipboard) {
      var text = copyBtn.getAttribute("data-copy-text");
      navigator.clipboard.writeText(text).then(function () {
        var orig = copyBtn.textContent;
        copyBtn.textContent = "Copied";
        setTimeout(function () {
          copyBtn.textContent = orig;
        }, 1200);
      });
      return;
    }

    var card = ev.target.closest(".queue-card");
    if (card) {
      var cards = getQueueCards();
      var idx = cards.indexOf(card);
      if (idx >= 0) focusCard(idx);
    }
  });

  // Keyboard triage shortcuts on the approval queue page.
  document.addEventListener("keydown", function (ev) {
    var modal = document.getElementById("sift-lightbox");
    if (modal && !modal.classList.contains("hidden")) {
      if (ev.key === "Escape") {
        closeLightbox();
      }
      return;
    }
    if (isEditable(document.activeElement)) return;

    var cards = getQueueCards();
    if (cards.length === 0) return;

    var idx = focusedIndex();
    if (idx < 0) return;

    if (ev.key === "j" || ev.key === "ArrowDown") {
      ev.preventDefault();
      focusCard(idx + 1);
    } else if (ev.key === "k" || ev.key === "ArrowUp") {
      ev.preventDefault();
      focusCard(idx - 1);
    } else if (ev.key === "a") {
      ev.preventDefault();
      var approveBtn = cards[idx].querySelector("[data-action='approve']");
      if (approveBtn) approveBtn.click();
    } else if (ev.key === "r" || ev.key === "x") {
      ev.preventDefault();
      var rejectBtn = cards[idx].querySelector("[data-action='reject']");
      if (rejectBtn) rejectBtn.click();
    } else if (ev.key === " " || ev.key === "Enter") {
      var preview = cards[idx].querySelector("[data-preview-src]");
      if (preview) {
        ev.preventDefault();
        preview.click();
      }
    }
  });

  // Platform-aware source form defaults.
  document.addEventListener("change", function (ev) {
    var sel = ev.target.closest("[data-platform-select]");
    if (!sel) return;
    var form = sel.closest("form");
    if (!form) return;
    var p = sel.value;
    var vBox = form.querySelector("input[name='include_videos']");
    var sBox = form.querySelector("input[name='include_shorts']");
    var iBox = form.querySelector("input[name='include_images']");
    if (p === "youtube") {
      if (vBox) vBox.checked = true;
      if (sBox) sBox.checked = true;
      if (iBox) iBox.checked = false;
    } else if (p === "twitter" || p === "instagram") {
      if (vBox) vBox.checked = true;
      if (sBox) sBox.checked = false;
      if (iBox) iBox.checked = true;
    }
  });

  // Keep focus pinned to a valid queue card after HTMX swaps out a triaged card.
  document.body.addEventListener("htmx:afterSwap", function () {
    var cards = getQueueCards();
    if (cards.length > 0 && !document.querySelector(".queue-card.is-focused")) {
      focusCard(0);
    }
  });
})();
