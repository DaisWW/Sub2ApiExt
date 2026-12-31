function fitPreview() {
  const artwork = document.querySelectorAll('svg:not(svg svg), canvas, img');
  if (!artwork.length) return;
  const root = document.documentElement;
  const style = document.createElement('style');
  document.head.append(style);
  function fit() {
    style.textContent = '';
    // Centered artwork can extend past the top and left, outside the scrollable area.
    let left = 0, top = 0, right = innerWidth, bottom = innerHeight;
    for (const node of artwork) {
      const box = node.getBoundingClientRect();
      if (!box.width || !box.height || box.right <= 0 || box.bottom <= 0 || box.top >= innerHeight || box.left >= innerWidth) continue;
      left = Math.min(left, box.left);
      top = Math.min(top, box.top);
      right = Math.max(right, box.right);
      bottom = Math.max(bottom, box.bottom);
    }
    if (left === 0 && top === 0 && right === innerWidth && bottom === innerHeight) return;
    // Keep long documents scrollable when another screen of content follows the artwork.
    if (root.scrollHeight - bottom >= innerHeight) return;
    const width = Math.max(right, root.scrollWidth) - left;
    const height = Math.max(bottom, root.scrollHeight) - top;
    const scale = Math.min(innerWidth / width, innerHeight / height);
    const x = (innerWidth - width * scale) / 2 - left * scale;
    const y = (innerHeight - height * scale) / 2 - top * scale;
    style.textContent = `html { overflow: hidden; transform-origin: 0 0; transform: translate(${x}px, ${y}px) scale(${scale}) } body { overflow: visible !important }`;
  }
  const observer = new ResizeObserver(fit);
  for (const node of artwork) observer.observe(node);
  window.addEventListener('resize', fit);
}
function preparePreview(cover) {
  window.addEventListener('load', () => requestAnimationFrame(() => {
    try {
      if (document.querySelector('svg[viewBox*="NaN"], svg[viewBox*="Infinity"]')) {
        window.dispatchEvent(new Event('resize'));
      }
      fitPreview();
    } finally {
      cover.remove();
    }
  }));
}
