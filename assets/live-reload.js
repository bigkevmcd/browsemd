(() => {
  const meta = document.querySelector('meta[name="browsemd-version"]');
  let current = meta ? meta.content : "";
  const url = "/.browsemd/version?path=" + encodeURIComponent(location.pathname);

  async function check() {
    if (document.hidden) {
      return;
    }
    let token;
    try {
      const response = await fetch(url, { cache: "no-store" });
      token = response.ok ? await response.text() : `status-${response.status}`;
    } catch {
      return; // Server unavailable; keep the current page and retry.
    }
    if (current === "") {
      current = token;
    } else if (token !== current) {
      location.reload();
    }
  }

  setInterval(check, 1000);
  document.addEventListener("visibilitychange", check);
})();
