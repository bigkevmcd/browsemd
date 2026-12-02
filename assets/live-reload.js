(() => {
  const meta = document.querySelector('meta[name="browsemd-version"]');
  const current = meta ? meta.content : "";
  const url = "/.browsemd/events?path=" + encodeURIComponent(decodeURIComponent(location.pathname));
  let events;
  let changed = false;

  function connect() {
    events = new EventSource(url);
    events.addEventListener("version", (event) => {
      if (current !== "" && event.data !== current) {
        changed = true;
        events.close();
        if (!document.hidden) {
          location.reload();
        }
      }
    });
  }

  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      events?.close();
    } else if (changed) {
      location.reload();
    } else {
      connect();
    }
  });
  if (!document.hidden) {
    connect();
  }
  addEventListener("pagehide", () => events?.close());
  addEventListener("pageshow", (event) => {
    if (event.persisted && !document.hidden) {
      connect();
    }
  });
})();
