(function () {
  "use strict";

  function isTextInput(el) {
    if (!el) return false;
    if (el.isContentEditable) return true;
    var tag = el.tagName;
    if (tag === "TEXTAREA" || tag === "SELECT") return true;
    if (tag === "INPUT") {
      var t = (el.type || "text").toLowerCase();
      return t !== "checkbox" && t !== "radio" && t !== "button" && t !== "submit";
    }
    return false;
  }

  function getMutedPref() {
    try {
      return window.localStorage.getItem("sift_muted") === "1";
    } catch (_) {
      return false;
    }
  }

  function setMutedPref(muted) {
    try {
      window.localStorage.setItem("sift_muted", muted ? "1" : "0");
    } catch (_) {
      // ignore storage errors
    }
  }

  function updateMuteButtons(muted) {
    document.querySelectorAll("[data-deck-mute]").forEach(function (btn) {
      btn.textContent = muted ? "Sound: Off (M)" : "Sound: On (M)";
    });
  }

  // --- Direct Review & Side-by-Side Duplicate Decks ---

  function getActiveDeck() {
    return document.querySelector("[data-deck]");
  }

  function getDeckSlides(deck) {
    return deck ? Array.from(deck.querySelectorAll(".review-slide")) : [];
  }

  function activeSlideIndex(deck) {
    var slides = getDeckSlides(deck);
    for (var i = 0; i < slides.length; i++) {
      if (slides[i].classList.contains("is-active")) return i;
    }
    return slides.length > 0 ? 0 : -1;
  }

  function teardownVideos(slide) {
    if (!slide) return;
    slide.querySelectorAll(".review-media-slot").forEach(function (slot) {
      if (slot.getAttribute("data-lazy-kind") === "video") {
        var vid = slot.querySelector("video");
        if (vid) {
          try {
            vid.pause();
            vid.removeAttribute("src");
            vid.load();
          } catch (_) {
            // ignore
          }
        }
        slot.innerHTML = "";
        slot.setAttribute("data-hydrated", "false");
      }
    });
  }

  function hydrateSlide(slide, deckKind) {
    if (!slide) return;
    var muted = getMutedPref();
    slide.querySelectorAll(".review-media-slot").forEach(function (slot) {
      var kind = slot.getAttribute("data-lazy-kind") || "image";
      var src = slot.getAttribute("data-lazy-src") || "";
      if (!src) return;

      if (slot.getAttribute("data-hydrated") !== "true") {
        slot.innerHTML = "";
        if (kind === "video") {
          var v = document.createElement("video");
          v.src = src;
          var poster = slot.getAttribute("data-lazy-poster");
          if (poster) v.poster = poster;
          v.controls = true;
          v.loop = true;
          v.playsInline = true;
          v.muted = muted;
          v.className = "max-h-full max-w-full bg-black";
          slot.appendChild(v);
        } else {
          var img = document.createElement("img");
          img.alt = slot.getAttribute("data-lazy-alt") || "";
          img.className = "max-h-full max-w-full object-contain";
          img.addEventListener("error", function () {
            var sourceUrl = slot.getAttribute("data-lazy-url") || "";
            slot.innerHTML = "";
            var box = document.createElement("div");
            box.className = "text-center p-6 space-y-2";
            var msg = document.createElement("div");
            msg.className = "text-xs font-mono text-mute";
            msg.textContent = "Remote preview unavailable";
            box.appendChild(msg);
            var actions = document.createElement("div");
            actions.className = "flex items-center justify-center gap-2";
            var retry = document.createElement("button");
            retry.type = "button";
            retry.className = "btn text-xs";
            retry.textContent = "Retry Preview";
            retry.addEventListener("click", function () {
              slot.setAttribute("data-hydrated", "false");
              var base = src.replace(/([?&])retry=\d+/, "");
              var sep = base.indexOf("?") >= 0 ? "&" : "?";
              slot.setAttribute("data-lazy-src", base + sep + "retry=" + Date.now());
              hydrateSlide(slide, deckKind);
            });
            actions.appendChild(retry);
            if (sourceUrl) {
              var link = document.createElement("a");
              link.href = sourceUrl;
              link.target = "_blank";
              link.rel = "noopener noreferrer";
              link.className = "btn text-xs";
              link.textContent = "Open Original";
              actions.appendChild(link);
            }
            box.appendChild(actions);
            slot.appendChild(box);
          });
          img.src = src;
          slot.appendChild(img);
        }
        slot.setAttribute("data-hydrated", "true");
      }

      if (kind === "video") {
        var videoEl = slot.querySelector("video");
        if (videoEl) {
          videoEl.muted = muted;
          if (deckKind === "queue") {
            var p = videoEl.play();
            if (p && typeof p.catch === "function") {
              p.catch(function () {
                videoEl.muted = true;
                videoEl.play().catch(function () {});
              });
            }
          }
        }
      }
    });
  }

  function preloadSlideImages(slide) {
    if (!slide) return;
    slide.querySelectorAll(".review-media-slot").forEach(function (slot) {
      var kind = slot.getAttribute("data-lazy-kind");
      var src = slot.getAttribute("data-lazy-src");
      var poster = slot.getAttribute("data-lazy-poster");
      if (kind === "image" && src) {
        var img = new Image();
        img.src = src;
      } else if (poster) {
        var pImg = new Image();
        pImg.src = poster;
      }
    });
  }

  function showDeckSlide(deck, index) {
    if (!deck) return;
    var slides = getDeckSlides(deck);
    var counter = deck.querySelector("[data-deck-counter]");
    var emptyEl = deck.querySelector("#deck-empty-state");
    var deckKind = deck.getAttribute("data-deck") || "queue";

    if (typeof deck._totalRemaining !== "number") {
      deck._totalRemaining = parseInt(deck.getAttribute("data-total") || String(slides.length), 10);
      if (isNaN(deck._totalRemaining)) deck._totalRemaining = slides.length;
    }

    if (slides.length === 0) {
      if (deck.getAttribute("data-has-more") === "true") {
        window.location.reload();
        return;
      }
      if (counter) {
        counter.textContent = deckKind === "duplicates" ? "Pair 0 / 0" : "0 / 0";
      }
      if (emptyEl) emptyEl.classList.remove("hidden");
      return;
    }

    if (index < 0) index = 0;
    if (index >= slides.length) index = slides.length - 1;

    slides.forEach(function (s, i) {
      if (i === index) {
        s.classList.remove("hidden");
        s.classList.add("is-active");
      } else {
        if (s.classList.contains("is-active")) {
          teardownVideos(s);
        }
        s.classList.remove("is-active");
        s.classList.add("hidden");
      }
    });

    hydrateSlide(slides[index], deckKind);
    if (index + 1 < slides.length) {
      preloadSlideImages(slides[index + 1]);
    }

    var totalShown = Math.max(deck._totalRemaining, slides.length);
    if (counter) {
      if (deckKind === "duplicates") {
        counter.textContent = "Pair " + (index + 1) + " / " + totalShown;
      } else {
        counter.textContent = (index + 1) + " / " + totalShown;
      }
    }
  }

  function initDeck() {
    var deck = getActiveDeck();
    if (!deck) return;
    updateMuteButtons(getMutedPref());
    showDeckSlide(deck, activeSlideIndex(deck));
  }

  // --- List View Queue Cards ---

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

  // --- Lightbox preview modal (for List view & Library) ---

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

  function toggleDeckMute(deck) {
    var nextMuted = !getMutedPref();
    setMutedPref(nextMuted);
    updateMuteButtons(nextMuted);
    if (!deck) return;
    var slides = getDeckSlides(deck);
    var idx = activeSlideIndex(deck);
    if (idx >= 0 && slides[idx]) {
      slides[idx].querySelectorAll("video").forEach(function (v) {
        v.muted = nextMuted;
      });
    }
  }

  function toggleSlidePlayback(slide) {
    if (!slide) return false;
    var vids = Array.from(slide.querySelectorAll("video"));
    if (vids.length === 0) return false;
    var anyPlaying = vids.some(function (v) {
      return !v.paused && !v.ended;
    });
    vids.forEach(function (v) {
      if (anyPlaying) {
        v.pause();
      } else {
        v.play().catch(function () {
          v.muted = true;
          v.play().catch(function () {});
        });
      }
    });
    return true;
  }

  document.addEventListener("click", function (ev) {
    var prevBtn = ev.target.closest("[data-deck-prev]");
    if (prevBtn) {
      var deckPrev = getActiveDeck();
      if (deckPrev) showDeckSlide(deckPrev, activeSlideIndex(deckPrev) - 1);
      return;
    }

    var nextBtn = ev.target.closest("[data-deck-next]");
    if (nextBtn) {
      var deckNext = getActiveDeck();
      if (deckNext) showDeckSlide(deckNext, activeSlideIndex(deckNext) + 1);
      return;
    }

    var muteBtn = ev.target.closest("[data-deck-mute]");
    if (muteBtn) {
      toggleDeckMute(getActiveDeck());
      return;
    }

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

    var card = ev.target.closest(".queue-card");
    if (card) {
      var cards = getQueueCards();
      var idx = cards.indexOf(card);
      if (idx >= 0) focusCard(idx);
    }
  });

  // Keyboard shortcuts across Review Deck, Duplicate Deck, and List view.
  document.addEventListener("keydown", function (ev) {
    if (ev.ctrlKey || ev.metaKey || ev.altKey) return;

    var modal = document.getElementById("sift-lightbox");
    if (modal && !modal.classList.contains("hidden")) {
      if (ev.key === "Escape") {
        closeLightbox();
      }
      return;
    }
    if (isTextInput(document.activeElement)) return;

    var deck = getActiveDeck();
    if (deck) {
      var slides = getDeckSlides(deck);
      if (slides.length === 0) return;
      var sIdx = activeSlideIndex(deck);
      if (sIdx < 0) return;
      var activeSlide = slides[sIdx];
      var deckKind = deck.getAttribute("data-deck") || "queue";

      if (ev.key === "j" || ev.key === "ArrowRight" || ev.key === "ArrowDown") {
        ev.preventDefault();
        showDeckSlide(deck, sIdx + 1);
        return;
      }
      if (ev.key === "k" || ev.key === "ArrowLeft" || ev.key === "ArrowUp") {
        ev.preventDefault();
        showDeckSlide(deck, sIdx - 1);
        return;
      }
      if (ev.key === "m") {
        ev.preventDefault();
        toggleDeckMute(deck);
        return;
      }
      if (ev.key === " ") {
        if (toggleSlidePlayback(activeSlide)) {
          ev.preventDefault();
        }
        return;
      }

      if (deckKind === "queue") {
        if (activeSlide.getAttribute("data-submitting") === "1") return;
        if (ev.key === "a") {
          ev.preventDefault();
          var approveBtn = activeSlide.querySelector("[data-action='approve']");
          if (approveBtn && !approveBtn.disabled) approveBtn.click();
        } else if (ev.key === "r" || ev.key === "x") {
          ev.preventDefault();
          var rejectBtn = activeSlide.querySelector("[data-action='reject']");
          if (rejectBtn) rejectBtn.click();
        }
        return;
      }

      if (deckKind === "rejected") {
        if (activeSlide.getAttribute("data-submitting") === "1") return;
        if (ev.key === "a") {
          ev.preventDefault();
          var restoreApproveBtn = activeSlide.querySelector("[data-action='approve']");
          if (restoreApproveBtn && !restoreApproveBtn.disabled) restoreApproveBtn.click();
        } else if (ev.key === "r") {
          ev.preventDefault();
          showDeckSlide(deck, sIdx + 1);
        }
        return;
      }

      if (deckKind === "duplicates") {
        if (activeSlide.getAttribute("data-submitting") === "1") return;
        if (ev.key === "1") {
          ev.preventDefault();
          var leftBtn = activeSlide.querySelector("[data-action='keep-left']");
          if (leftBtn) leftBtn.click();
        } else if (ev.key === "2" || ev.key === "b") {
          ev.preventDefault();
          var bothBtn = activeSlide.querySelector("[data-action='keep-both']");
          if (bothBtn) bothBtn.click();
        } else if (ev.key === "3") {
          ev.preventDefault();
          var rightBtn = activeSlide.querySelector("[data-action='keep-right']");
          if (rightBtn) rightBtn.click();
        } else if (ev.key === "r" || ev.key === "x") {
          ev.preventDefault();
          var rejBoth = activeSlide.querySelector("[data-action='reject-both']") || activeSlide.querySelector("[data-action='keep-right']");
          if (rejBoth) rejBoth.click();
        }
        return;
      }
    }

    // Fallback: List view keyboard navigation.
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
      var listApprove = cards[idx].querySelector("[data-action='approve']");
      if (listApprove) listApprove.click();
    } else if (ev.key === "r" || ev.key === "x") {
      ev.preventDefault();
      var listReject = cards[idx].querySelector("[data-action='reject']");
      if (listReject) listReject.click();
    } else if (ev.key === " " || ev.key === "Enter") {
      var preview = cards[idx].querySelector("[data-preview-src]");
      if (preview) {
        ev.preventDefault();
        preview.click();
      }
    }
  });

  document.addEventListener("submit", function (ev) {
    var message = ev.target.getAttribute("data-confirm");
    if (message && !window.confirm(message)) ev.preventDefault();
  });

  document.addEventListener("change", function (ev) {
    if (ev.target.matches("select[data-submit-on-change]")) {
      ev.target.form.requestSubmit();
      return;
    }

    // Platform-aware source form defaults.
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
    } else if (p === "twitter") {
      if (vBox) vBox.checked = true;
      if (sBox) sBox.checked = false;
      if (iBox) iBox.checked = true;
    } else if (p === "instagram") {
      if (vBox) vBox.checked = true;
      if (sBox) sBox.checked = true;
      if (iBox) iBox.checked = true;
    }
  });

  // htmx leaves the page as it is when an action fails, so say what went wrong.
  // Actions come from forms. What refreshes on its own just tries again.
  function showActionError(ctx, message) {
    if (!ctx || !ctx.sourceElement.closest("form")) return;
    var box = document.getElementById("action-error");
    box.textContent = message;
    box.classList.toggle("hidden", !message);
  }

  document.addEventListener("htmx:response:error", function (ev) {
    var ctx = ev.detail.ctx;
    if (ctx.response.headers.get("HX-Redirect")) return;
    showActionError(ctx, ctx.text.trim() || "sift answered with error " + ctx.response.status + ".");
  });

  document.addEventListener("htmx:error", function (ev) {
    var error = ev.detail.error; // just "timeout" for a request that took too long
    showActionError(ev.detail.ctx, "The action failed: " + (error.message || error));
  });

  document.addEventListener("htmx:before:request", function (ev) {
    // The second half of a double click waits until the first is answered.
    if (!ev.detail.ctx.sourceElement.isConnected) {
      ev.preventDefault();
      return;
    }
    showActionError(ev.detail.ctx, "");
    var slide = ev.detail.ctx.sourceElement.closest(".review-slide");
    if (!slide) return;
    slide.setAttribute("data-submitting", "1");
    teardownVideos(slide);
  });

  var triageSwaps = new WeakMap();
  document.addEventListener("htmx:before:swap", function (ev) {
    var ctx = ev.detail.ctx;
    var target = ctx.target;
    if (target instanceof Element && target.classList.contains("review-slide")) {
      var deck = target.closest("[data-deck]");
      triageSwaps.set(ctx, {
        target: target,
        deck: deck,
        index: target.classList.contains("is-active") ? activeSlideIndex(deck) : null
      });
    } else if (target instanceof Element && target.classList.contains("queue-card")) {
      triageSwaps.set(ctx, { target: target, index: focusedIndex() });
    }
  });

  function setBulkCount(form, left) {
    form.querySelector("button span").textContent = "(" + left + ")";
    form.classList.toggle("hidden", left <= 0);
  }

  // The buttons for many at once leave out what was decided on since.
  function dropFromBulk(decided) {
    var ids = ["data-item-id", "data-left-id", "data-right-id"].map(function (name) {
      return decided.getAttribute(name);
    });
    document.querySelectorAll("form[data-bulk]").forEach(function (form) {
      form.querySelectorAll("input[name='id']").forEach(function (input) {
        if (ids.indexOf(input.value) >= 0) input.remove();
      });
      setBulkCount(form, form.querySelectorAll("input[name='id']").length);
    });
    var similar = document.getElementById("clear-similar");
    if (similar && decided.getAttribute("data-match-kind") === "similar") {
      setBulkCount(similar, parseInt(similar.querySelector("button span").textContent.slice(1), 10) - 1);
    }
  }

  // htmx dispatches on document when an outer swap detaches the requesting form.
  document.addEventListener("htmx:after:swap", function (ev) {
    var change = triageSwaps.get(ev.detail.ctx);
    if (!change || change.target.isConnected) return;
    dropFromBulk(change.target);
    if (change.deck) {
      change.deck._totalRemaining = Math.max(0, change.deck._totalRemaining - 1);
      showDeckSlide(change.deck, change.index === null ? activeSlideIndex(change.deck) : change.index);
    } else if (!document.querySelector(".queue-card.is-focused")) {
      focusCard(change.index);
    }
  });

  document.addEventListener("htmx:finally:request", function (ev) {
    var slide = ev.detail.ctx.sourceElement.closest(".review-slide");
    if (!slide || !slide.isConnected) return;
    slide.removeAttribute("data-submitting");
    var deck = slide.closest("[data-deck]");
    if (slide.classList.contains("is-active")) hydrateSlide(slide, deck.getAttribute("data-deck"));
  });

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", initDeck);
  } else {
    initDeck();
  }
})();
