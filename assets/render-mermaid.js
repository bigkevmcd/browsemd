mermaid.initialize({
  startOnLoad: false,
  securityLevel: "strict",
  suppressErrorRendering: true,
  theme: matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "default",
});

async function renderDiagrams() {
  const blocks = document.querySelectorAll("pre > code.language-mermaid");
  for (const [index, block] of blocks.entries()) {
    let id = `browsemd-mermaid-${index}`;
    while (document.getElementById(id) || document.getElementById(`d${id}`)) {
      id += "-diagram";
    }
    try {
      const { svg } = await mermaid.render(id, block.textContent);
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
      document.getElementById(`d${id}`)?.remove();
    }
  }
}

renderDiagrams();
