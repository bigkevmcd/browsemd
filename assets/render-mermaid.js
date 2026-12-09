mermaid.initialize({
  startOnLoad: false,
  securityLevel: "strict",
  suppressErrorRendering: true,
  theme: matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "default",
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
      const match = line.match(/^(\s*)([A-Z]+-+>>?[A-Z]+:\s*)(.*)$/);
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
      diagram.innerHTML = svg;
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
