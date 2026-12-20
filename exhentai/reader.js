(function () {
  "use strict";

  // -----------------------------------------------------------
  // 1. 爬虫与智能缓存模块（仅在点击打开阅读器后触发请求）
  // -----------------------------------------------------------
  let PAGE_URLS = [];
  const CACHE = Object.create(null);       // index -> imgSrc
  const REQS = Object.create(null);        // index -> Promise<string|null>
  const RELOAD_KEYS = Object.create(null); // index -> nl token

  const PRELOAD_AHEAD = 3;

  const getSrc = (index) => {
    if (index < 0 || index >= PAGE_URLS.length) return Promise.resolve(null);
    if (CACHE[index]) return Promise.resolve(CACHE[index]);
    if (REQS[index]) return REQS[index];

    const p = fetch(PAGE_URLS[index])
      .then((r) => r.text())
      .then((html) => {
        const doc = new DOMParser().parseFromString(html, "text/html");

        const img = doc.getElementById("img");
        const src = img ? img.src : null;

        const loadFail = doc.getElementById("loadfail");
        if (loadFail) {
          const onclick = loadFail.getAttribute("onclick");
          const match = onclick ? onclick.match(/nl\('([^']+)'\)/) : null;
          if (match && match[1]) {
            RELOAD_KEYS[index] = match[1];
          }
        }

        if (src) CACHE[index] = src;
        delete REQS[index];
        return src;
      })
      .catch(() => {
        delete REQS[index];
        return null;
      });

    REQS[index] = p;
    return p;
  };

  const preload = (i) => {
    for (let j = 1; j <= PRELOAD_AHEAD; j++) {
      getSrc(i + j).then((u) => {
        if (u) new Image().src = u;
      });
    }
  };

  // -----------------------------------------------------------
  // 2. 启动按钮（零外部依赖，不加载 React / unpkg）
  // -----------------------------------------------------------
  const btn = document.createElement("button");
  btn.innerText = "翻页阅读器";
  btn.style.cssText =
    "position:fixed; top:10px; right:10px; z-index:999999; padding:10px; background:#e91e63; color:#fff; border:none; cursor:pointer; font-weight:bold; box-shadow:0 2px 5px rgba(0,0,0,0.5); border-radius:4px;";
  document.body.appendChild(btn);

  // -----------------------------------------------------------
  // 3. 原生阅读器实现（交互与样式与原 React 版保持一致）
  // -----------------------------------------------------------
  btn.onclick = () => {
    const gdt =
      document.querySelector("#gdt") || document.querySelector(".gdt");
    PAGE_URLS = gdt
      ? Array.from(gdt.querySelectorAll("a"))
          .map((a) => a.href)
          .filter((href) => href.includes("/s/"))
      : [];

    if (!PAGE_URLS.length) return alert("No links");

    document.body.innerHTML = "";
    Object.assign(document.body.style, {
      margin: "0",
      background: "#000",
      overflow: "hidden",
    });

    let index = 0;
    let src = null;
    let isError = false;
    let scale = 1;
    let offset = { x: 0, y: 0 };
    let isDragging = false;
    let dragStart = { x: 0, y: 0 };
    let lastOffset = { x: 0, y: 0 };
    let lastTap = 0;
    let loadSeq = 0;

    // 根容器
    const stage = document.createElement("div");
    stage.style.cssText =
      "position:relative; display:grid; justify-items:center; width:100vw; height:100vh; background:#000; overflow:hidden; touch-action:none; user-select:none; cursor:default;";

    // Layer 1: Loading Text
    const loaderEl = document.createElement("div");
    loaderEl.style.cssText =
      "grid-area:1/1; color:#666; font-size:20px; font-weight:bold; z-index:0; align-self:center;";
    loaderEl.textContent = "Fetching Info...";

    // Layer 2: Image
    const imgEl = document.createElement("img");
    imgEl.draggable = false;
    imgEl.style.cssText =
      "grid-area:1/1; max-width:100vw; max-height:100vh; object-fit:contain; pointer-events:none; z-index:1; will-change:transform; display:none;";

    // Layer 3: Reload Button
    const reloadBtn = document.createElement("button");
    reloadBtn.type = "button";
    reloadBtn.textContent = "⚠️ 点击重新加载";
    reloadBtn.style.cssText =
      "grid-area:1/1; z-index:10; padding:15px 30px; font-size:18px; background:#ff5722; color:white; border:none; border-radius:8px; box-shadow:0 4px 10px rgba(0,0,0,0.5); cursor:pointer; align-self:center; display:none;";

    // Layer 4: Page Number
    const pageEl = document.createElement("div");
    pageEl.style.cssText =
      "position:absolute; bottom:20px; color:#ccc; background:rgba(0,0,0,0.5); padding:4px 8px; border-radius:4px; font-size:12px; pointer-events:none; z-index:2;";

    stage.append(loaderEl, imgEl, reloadBtn, pageEl);
    document.body.appendChild(stage);

    const updateTransform = () => {
      stage.style.cursor = isDragging ? "grabbing" : "default";
      imgEl.style.transition = isDragging ? "none" : "transform 0.2s";
      imgEl.style.transform = `translate(${offset.x}px, ${offset.y}px) scale(${scale})`;
    };

    const updateUI = () => {
      loaderEl.textContent = src ? "Loading Image..." : "Fetching Info...";
      pageEl.textContent = `${index + 1} / ${PAGE_URLS.length}`;
      reloadBtn.style.display = isError ? "block" : "none";

      if (src && !isError) {
        if (imgEl.getAttribute("src") !== src) {
          imgEl.src = src;
        }
        imgEl.style.display = "block";
      } else {
        imgEl.removeAttribute("src");
        imgEl.style.display = "none";
      }
      updateTransform();
    };

    const goTo = (nextIdx) => {
      const clamped = Math.max(0, Math.min(nextIdx, PAGE_URLS.length - 1));
      if (clamped === index && loadSeq > 0) return;
      index = clamped;
      const mySeq = ++loadSeq;

      scale = 1;
      offset = { x: 0, y: 0 };
      lastOffset = { x: 0, y: 0 };
      isDragging = false;
      isError = false;
      src = null;
      updateUI();

      getSrc(index).then((u) => {
        if (mySeq !== loadSeq) return;
        src = u;
        if (!u && RELOAD_KEYS[index]) isError = true;
        updateUI();
      });

      preload(index);
    };

    const next = () => goTo(index + 1);
    const prev = () => goTo(index - 1);

    imgEl.addEventListener("error", () => {
      if (!src) return;
      isError = true;
      updateUI();
    });

    // Reload with ?nl=...
    const handleReload = () => {
      const nlKey = RELOAD_KEYS[index];
      if (!nlKey) {
        alert(
          "No reload key found for this page (try waiting a bit or the page is hard-broken)."
        );
        return;
      }

      const currentUrl = PAGE_URLS[index];
      const baseUrl = currentUrl.split("?")[0];
      const newUrl = `${baseUrl}?nl=${nlKey}`;
      console.log(`Reloading: ${currentUrl} -> ${newUrl}`);

      PAGE_URLS[index] = newUrl;
      delete CACHE[index];
      delete REQS[index];

      const mySeq = ++loadSeq;
      src = null;
      isError = false;
      updateUI();

      getSrc(index).then((u) => {
        if (mySeq !== loadSeq) return;
        src = u;
        if (!u) isError = true;
        updateUI();
      });
    };

    reloadBtn.addEventListener("pointerdown", (e) => e.stopPropagation());
    reloadBtn.addEventListener("pointerup", (e) => e.stopPropagation());
    reloadBtn.addEventListener("click", (e) => {
      e.stopPropagation();
      handleReload();
    });

    // 键盘监听（保持与原版一致：ArrowLeft 下一页，ArrowRight 上一页）
    window.addEventListener("keydown", (e) => {
      if (e.key === "ArrowLeft") next();
      if (e.key === "ArrowRight") prev();
    });

    // 手势监听
    stage.addEventListener("pointerdown", (e) => {
      e.preventDefault();
      isDragging = true;
      dragStart = { x: e.clientX, y: e.clientY };
      updateTransform();
    });

    stage.addEventListener("pointermove", (e) => {
      if (!isDragging) return;
      offset = {
        x: lastOffset.x + (e.clientX - dragStart.x),
        y: lastOffset.y + (e.clientY - dragStart.y),
      };
      updateTransform();
    });

    stage.addEventListener("pointerup", (e) => {
      isDragging = false;
      lastOffset = { x: offset.x, y: offset.y };
      updateTransform();

      if (Math.hypot(e.clientX - dragStart.x, e.clientY - dragStart.y) > 10) {
        return;
      }

      const w = window.innerWidth;
      const x = e.clientX;
      const now = Date.now();

      if (scale === 1) {
        if (x < w * 0.35) return next();
        if (x > w * 0.65) return prev();
      }

      if (x >= w * 0.35 && x <= w * 0.65) {
        if (now - lastTap < 300) {
          if (scale === 1) {
            scale = 2;
          } else {
            scale = 1;
            offset = { x: 0, y: 0 };
            lastOffset = { x: 0, y: 0 };
          }
          lastTap = 0;
          updateTransform();
        } else {
          lastTap = now;
        }
      }
    });

    stage.addEventListener("pointerleave", () => {
      if (!isDragging) return;
      isDragging = false;
      lastOffset = { x: offset.x, y: offset.y };
      updateTransform();
    });

    // 仅在点击进入阅读器时加载第 1 页并触发预加载
    goTo(0);
  };
})();