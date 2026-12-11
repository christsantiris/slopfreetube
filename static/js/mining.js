(() => {
  let active = false;
  let controller = null;

  function syncButtons() {
    document.querySelectorAll('[data-mine-start]').forEach(button => {
      button.disabled = active;
      button.setAttribute('aria-busy', String(active));
      button.classList.toggle('htmx-request', active);
    });
  }

  function replaceHTML(id, html) {
    const target = document.getElementById(id);
    if (!target) return;
    target.innerHTML = html;
    window.htmx.process(target);
    syncButtons();
  }

  function appendVideo(event) {
    const form = document.getElementById('filter-form');
    const grid = document.getElementById('video-grid');
    if (!form || !grid) return;
    const filters = new FormData(form);
    const topicID = Number(filters.get('topic_id'));
    // The user can change topics or filters while mining. Only add cards that
    // belong in the current view; every result is still saved on the server.
    if ((topicID !== 0 && topicID !== event.topicID) ||
        filters.get('saved') === 'true' ||
        event.subscriberCount > Number(filters.get('max_subs')) ||
        event.durationSeconds < Number(filters.get('min_minutes')) * 60) return;
    const id = 'video-card-' + event.videoID;
    if (document.getElementById(id)) return;
    grid.insertAdjacentHTML('beforeend', event.html);
    const card = document.getElementById(id);
    if (card) window.htmx.process(card);
    const empty = document.getElementById('feed-empty');
    if (empty) empty.remove();
    const count = document.getElementById('video-count');
    if (count) count.textContent = String(grid.children.length);
  }

  function showConnectionError() {
    const status = document.getElementById('mine-status');
    if (!status) return;
    status.textContent = 'Mining connection interrupted. Videos already added are saved. Refresh or mine again to continue.';
  }

  async function mine() {
    if (active) return;
    const form = document.getElementById('filter-form');
    if (!form) return;
    const params = new URLSearchParams(new FormData(form));
    active = true;
    controller = new AbortController();
    syncButtons();
    let finished = false;
    try {
      const response = await fetch('/mine', {
        method: 'POST',
        headers: { Accept: 'application/x-ndjson' },
        body: params,
        signal: controller.signal,
      });
      if (!response.ok || !response.body) throw new Error('Mining request failed');
      if (!response.headers.get('Content-Type')?.includes('application/x-ndjson')) {
        throw new Error('Streaming response unavailable');
      }
      const reader = response.body.getReader();
      const decoder = new TextDecoder();
      let buffer = '';
      const handleLine = line => {
        if (!line.trim()) return;
        const event = JSON.parse(line);
        switch (event.type) {
          case 'workspace': replaceHTML('workspace-shell', event.html); break;
          case 'status': replaceHTML('mine-status', event.html); break;
          case 'video': appendVideo(event); break;
          case 'done': finished = true; break;
        }
      };
      while (true) {
        const { value, done } = await reader.read();
        buffer += decoder.decode(value, { stream: !done });
        let newline;
        while ((newline = buffer.indexOf('\n')) !== -1) {
          handleLine(buffer.slice(0, newline));
          buffer = buffer.slice(newline + 1);
        }
        if (done) {
          if (buffer.trim()) handleLine(buffer);
          break;
        }
      }
      if (!finished) throw new Error('Mining stream ended early');
    } catch (error) {
      if (error.name !== 'AbortError') showConnectionError();
    } finally {
      // A rendering or parsing failure should also cancel pending server work.
      controller.abort();
      controller = null;
      active = false;
      syncButtons();
    }
  }

  document.addEventListener('click', event => {
    if (!event.target.closest('[data-mine-start]')) return;
    event.preventDefault();
    mine();
  });
  document.addEventListener('htmx:afterSwap', syncButtons);
  window.addEventListener('pagehide', () => controller?.abort());
})();
