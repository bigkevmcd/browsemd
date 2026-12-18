(() => {
  const box = document.getElementById("sidebar-toggle");
  if (!box) {
    return;
  }
  const key = "browsemd-sidebar";
  try {
    if (localStorage.getItem(key) === "hidden") {
      box.checked = false;
    }
  } catch {}
  box.addEventListener("change", () => {
    try {
      localStorage.setItem(key, box.checked ? "shown" : "hidden");
    } catch {}
  });
})();
