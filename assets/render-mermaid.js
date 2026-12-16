mermaid.initialize({
  startOnLoad: false,
  securityLevel: "strict",
  suppressErrorRendering: true,
  theme: matchMedia("(prefers-color-scheme: dark)").matches ? "redux-dark-color" : "redux-color",
});

function decodeHtmlEntities(text) {
  const textarea = document.createElement("textarea");
  textarea.innerHTML = text;
  return textarea.value;
}

function sanitizeMermaidSource(source) {
  const lines = source.split('\n');
  const isSequenceDiagram = lines[0]?.trim().toLowerCase().startsWith('sequencediagram');

  if (isSequenceDiagram) {
    return lines.map(line => {
      const match = line.match(/^(\s*)(\w+\s*(?:-{1,2}>>?|-{1,2}[x)])[+-]?\s*\w+\s*:\s*)(.*)$/);
      if (match) {
        const [, indent, arrow, message] = match;
        const sanitizedMessage = message.replace(/;/g, ',');
        return indent + arrow + sanitizedMessage;
      }
      return line;
    }).join('\n');
  }

  return source;
}

async function renderDiagrams() {
  const blocks = document.querySelectorAll("pre > code.language-mermaid");
  for (const [index, block] of blocks.entries()) {
    let id = `browsemd-mermaid-${index}`;
    while (document.getElementById(id) || document.getElementById(`d${id}`)) {
      id += "-diagram";
    }
    try {
      let diagramSource = decodeHtmlEntities(block.textContent);
      diagramSource = sanitizeMermaidSource(diagramSource);
      const result = await mermaid.render(id, diagramSource);
      const svg = typeof result === 'string' ? result : result.svg;
      const diagram = document.createElement("div");
      diagram.className = "mermaid-diagram";
      const controls = document.createElement("div");
      controls.className = "mermaid-zoom-controls";
      controls.setAttribute("role", "group");
      controls.setAttribute("aria-label", "Diagram zoom controls");

      const viewport = document.createElement("div");
      viewport.className = "mermaid-viewport";
      viewport.tabIndex = 0;
      viewport.setAttribute("role", "region");
      viewport.setAttribute("aria-label", "Diagram, scroll to view");

      const zoomLevel = document.createElement("span");
      zoomLevel.className = "mermaid-zoom-level";
      zoomLevel.setAttribute("aria-live", "polite");

      const zoomButtons = [
        { label: "Zoom out", text: "−", change: -0.25 },
        { label: "Zoom in", text: "+", change: 0.25 },
      ];
      let scale = 1;
      const setZoom = (value) => {
        scale = Math.min(3, Math.max(0.5, value));
        viewport.classList.toggle("zoomed", scale > 1);
        viewport.querySelector("svg").style.width = `${scale * 100}%`;
        viewport.querySelector("svg").style.maxWidth = "none";
        zoomLevel.textContent = `${Math.round(scale * 100)}%`;
        controls.querySelector('[aria-label="Zoom out"]').disabled = scale <= 0.5;
        controls.querySelector('[aria-label="Zoom in"]').disabled = scale >= 3;
      };

      for (const { label, text, change } of zoomButtons) {
        const button = document.createElement("button");
        button.type = "button";
        button.setAttribute("aria-label", label);
        button.textContent = text;
        button.addEventListener("click", () => setZoom(scale + change));
        controls.append(button);
      }

      const reset = document.createElement("button");
      reset.type = "button";
      reset.setAttribute("aria-label", "Reset zoom");
      reset.textContent = "Reset";
      reset.addEventListener("click", () => setZoom(1));
      controls.append(zoomLevel, reset);
      viewport.innerHTML = svg;
      diagram.append(controls, viewport);
      setZoom(1);
      block.parentElement.replaceWith(diagram);
    } catch (error) {
      console.error("Unable to render Mermaid diagram:", error);
      const message = document.createElement("p");
      message.className = "mermaid-error";
      message.textContent = "Unable to render Mermaid diagram. The source is shown below.";
      block.parentElement.before(message);
      document.getElementById(id)?.remove();
      document.getElementById(`d${id}`)?.remove();
    }
  }
}

renderDiagrams();
