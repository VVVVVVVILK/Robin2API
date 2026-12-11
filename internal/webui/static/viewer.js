/* Robin console: the remote browser window.
   The server runs a browser on the operator's behalf (for Google authorisation with the account's own
   fingerprint and exit). This window shows what that browser shows over a WebSocket and forwards mouse,
   wheel, keyboard, paste and typed text to it, so the authorisation can be completed from the console. */
(() => {
  'use strict';

  const STATUS_TEXT = {
    starting: '正在服务器上启动浏览器…',
    waiting: '请在这个窗口里登录 Google 账号并点「同意」',
    finishing: '正在完成授权…',
    open: '请在这个窗口里完成操作，然后点右上角的「保存登录状态」',
    saving: '正在保存登录状态…',
    done: '已完成',
    failed: '没有完成',
  };

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  // open shows the window and connects to url. Returns a controller with close().
  // onStatus(status, error) and onClose() are optional callbacks; actions is an optional list of
  // { label, onClick } buttons shown in the toolbar next to "关闭".
  function open(opts) {
    const options = Object.assign({ title: '服务器上的浏览器', url: '', onStatus: null, onClose: null, actions: [] }, opts || {});
    let socket = null;
    let openedOnce = false;
    let disposed = false;
    let reconnectTimer = 0;
    let frame = null;
    let pendingFrame = null;
    let drawSequence = 0;
    let pendingMove = null;
    let moveFrame = 0;
    let actualSize = false;
    let status = '';
    const pressed = new Map();

    const root = el('div', 'viewer-root');
    root.setAttribute('role', 'dialog');
    root.setAttribute('aria-modal', 'true');
    root.setAttribute('aria-label', options.title);
    const bar = el('header', 'viewer-bar');
    const title = el('div', 'viewer-title', options.title);
    const address = el('div', 'viewer-address');
    address.textContent = '';
    const statusNode = el('div', 'viewer-status', '正在连接…');
    const sizeButton = el('button', 'viewer-btn', '原始大小');
    sizeButton.type = 'button';
    sizeButton.hidden = true;
    const closeButton = el('button', 'viewer-btn viewer-close', '关闭');
    closeButton.type = 'button';
    const actionButtons = (Array.isArray(options.actions) ? options.actions : []).map((action) => {
      const node = el('button', 'viewer-btn', (action && action.label) || '');
      node.type = 'button';
      node.onclick = () => { if (action && typeof action.onClick === 'function') action.onClick(); };
      return node;
    });
    bar.append(title, address, statusNode, sizeButton, ...actionButtons, closeButton);
    const stage = el('div', 'viewer-stage');
    const canvas = el('canvas', 'viewer-canvas');
    canvas.width = 1280;
    canvas.height = 800;
    const sink = el('textarea', 'viewer-sink');
    sink.tabIndex = 0;
    sink.setAttribute('autocomplete', 'off');
    sink.setAttribute('autocapitalize', 'off');
    sink.setAttribute('aria-label', '远程浏览器键盘输入');
    const dialogPanel = el('div', 'viewer-dialog');
    dialogPanel.hidden = true;
    const dialogMessage = el('div', 'viewer-dialog-message');
    const dialogInput = el('input', 'viewer-dialog-input');
    dialogInput.type = 'text';
    const dialogButtons = el('div', 'viewer-dialog-buttons');
    const dialogOk = el('button', 'btn-accent', '确定');
    dialogOk.type = 'button';
    const dialogCancel = el('button', 'close-ticket', '取消');
    dialogCancel.type = 'button';
    dialogButtons.append(dialogOk, dialogCancel);
    dialogPanel.append(dialogMessage, dialogInput, dialogButtons);
    stage.append(canvas, sink, dialogPanel);
    root.append(bar, stage);
    document.body.appendChild(root);

    const ctx = canvas.getContext('2d');
    ctx.fillStyle = '#101418';
    ctx.fillRect(0, 0, canvas.width, canvas.height);

    const focusSink = () => sink.focus({ preventScroll: true });

    function send(message) {
      if (socket && socket.readyState === WebSocket.OPEN) socket.send(JSON.stringify(message));
    }

    // Inputs carry the page they are meant for: the one shown in the last frame.
    function sendInput(message) {
      if (frame) send(Object.assign({}, message, { context: frame.context }));
    }

    function setStatus(next, error) {
      status = next;
      statusNode.textContent = error || STATUS_TEXT[next] || next || '';
      statusNode.classList.toggle('is-error', Boolean(error));
      if (options.onStatus) options.onStatus(next, error || '');
    }

    function receive(message) {
      if (message.type === 'status') {
        setStatus(message.status || '', message.error || '');
      } else if (message.type === 'dialog') {
        showDialog(message.dialog);
      } else if (message.type === 'frame') {
        pendingFrame = message;
      }
    }

    function showDialog(dialog) {
      if (!dialog) {
        dialogPanel.hidden = true;
        return;
      }
      dialogMessage.textContent = dialog.message || '';
      dialogInput.value = dialog.value || '';
      dialogInput.hidden = dialog.kind !== 'prompt';
      dialogCancel.hidden = dialog.kind === 'alert';
      dialogPanel.hidden = false;
      (dialog.kind === 'prompt' ? dialogInput : dialogOk).focus();
    }

    function answerDialog(accept) {
      const text = dialogInput.value;
      dialogPanel.hidden = true;
      send({ type: 'dialog', accept, text });
      focusSink();
    }
    dialogOk.addEventListener('click', () => answerDialog(true));
    dialogCancel.addEventListener('click', () => answerDialog(false));
    dialogInput.addEventListener('keydown', (event) => {
      if (event.key === 'Enter') {
        event.preventDefault();
        answerDialog(true);
      } else if (event.key === 'Escape') {
        event.preventDefault();
        answerDialog(false);
      }
      event.stopPropagation();
    });

    // draw decodes one JPEG frame onto the canvas; a frame decoded later than a newer one is dropped.
    async function draw(blob) {
      const meta = pendingFrame;
      if (!meta) return;
      const sequence = ++drawSequence;
      const bitmap = await createImageBitmap(blob);
      if (sequence !== drawSequence || disposed) {
        bitmap.close();
        return;
      }
      if (canvas.width !== bitmap.width) canvas.width = bitmap.width;
      if (canvas.height !== bitmap.height) canvas.height = bitmap.height;
      ctx.drawImage(bitmap, 0, 0);
      bitmap.close();
      const first = frame === null;
      frame = meta;
      address.textContent = meta.url || '';
      title.textContent = meta.title || options.title;
      root.setAttribute('aria-label', meta.title || options.title);
      sizeButton.hidden = false;
      if (first) {
        layout();
        focusSink();
      }
    }

    // layout fits the picture into the window, or shows it at its original size when asked for
    function layout() {
      if (!frame) return;
      let scale = 1;
      if (!actualSize) {
        const rect = stage.getBoundingClientRect();
        scale = Math.min(1, rect.width / frame.width, rect.height / frame.height);
      }
      canvas.style.width = `${Math.round(frame.width * scale)}px`;
      canvas.style.height = `${Math.round(frame.height * scale)}px`;
    }
    sizeButton.addEventListener('click', () => {
      actualSize = !actualSize;
      sizeButton.textContent = actualSize ? '适应窗口' : '原始大小';
      layout();
    });
    window.addEventListener('resize', layout);

    // remotePoint converts a position on the canvas into page coordinates
    function remotePoint(event) {
      const rect = canvas.getBoundingClientRect();
      return {
        x: Math.min(Math.max(((event.clientX - rect.left) / rect.width) * frame.width, 0), frame.width - 1),
        y: Math.min(Math.max(((event.clientY - rect.top) / rect.height) * frame.height, 0), frame.height - 1),
      };
    }

    function flushMove() {
      cancelAnimationFrame(moveFrame);
      moveFrame = 0;
      if (pendingMove) sendInput(Object.assign({ type: 'pointer', action: 'move' }, pendingMove));
      pendingMove = null;
    }

    canvas.addEventListener('pointerdown', (event) => {
      if (!frame || event.pointerType === 'touch') return;
      event.preventDefault();
      focusSink();
      try { canvas.setPointerCapture(event.pointerId); } catch {}
      flushMove();
      sendInput(Object.assign({ type: 'pointer', action: 'down', button: event.button }, remotePoint(event)));
    });
    canvas.addEventListener('pointermove', (event) => {
      if (!frame || event.pointerType === 'touch') return;
      pendingMove = remotePoint(event);
      if (moveFrame === 0) moveFrame = requestAnimationFrame(flushMove);
    });
    canvas.addEventListener('pointerup', (event) => {
      if (!frame || event.pointerType === 'touch') return;
      flushMove();
      sendInput(Object.assign({ type: 'pointer', action: 'up', button: event.button }, remotePoint(event)));
    });
    canvas.addEventListener('wheel', (event) => {
      if (!frame) return;
      event.preventDefault();
      const unit = event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? frame.height : 1;
      flushMove();
      const point = remotePoint(event);
      sendInput({ type: 'wheel', x: point.x, y: point.y, dx: event.deltaX * unit, dy: event.deltaY * unit });
    }, { passive: false });

    // A tap (touch) is sent as a click, a one-finger drag as page scrolling.
    let touch = null;
    canvas.addEventListener('pointerdown', (event) => {
      if (!frame || event.pointerType !== 'touch') return;
      touch = { id: event.pointerId, startX: event.clientX, startY: event.clientY, lastX: event.clientX, lastY: event.clientY, scrolling: false };
    });
    canvas.addEventListener('pointermove', (event) => {
      if (!frame || !touch || touch.id !== event.pointerId || actualSize) return;
      if (!touch.scrolling && Math.hypot(event.clientX - touch.startX, event.clientY - touch.startY) < 8) return;
      touch.scrolling = true;
      const scale = canvas.getBoundingClientRect().width / frame.width || 1;
      const point = remotePoint(event);
      sendInput({ type: 'wheel', x: point.x, y: point.y, dx: (touch.lastX - event.clientX) / scale, dy: (touch.lastY - event.clientY) / scale });
      touch.lastX = event.clientX;
      touch.lastY = event.clientY;
    });
    canvas.addEventListener('pointerup', (event) => {
      if (!frame || !touch || touch.id !== event.pointerId) return;
      const tapped = !touch.scrolling;
      touch = null;
      if (!tapped) return;
      const point = remotePoint(event);
      focusSink();
      sendInput({ type: 'pointer', action: 'move', x: point.x, y: point.y });
      sendInput({ type: 'pointer', action: 'down', x: point.x, y: point.y, button: 0 });
      sendInput({ type: 'pointer', action: 'up', x: point.x, y: point.y, button: 0 });
    });

    function press(key) {
      sendInput({ type: 'key', action: 'down', key });
      sendInput({ type: 'key', action: 'up', key });
    }

    function releaseKeys(match) {
      for (const [code, key] of pressed) {
        if (match && !match(key)) continue;
        pressed.delete(code);
        sendInput({ type: 'key', action: 'up', key });
      }
    }

    // Typed text is sent key by key; text composed in an input method and pasted text is sent as text.
    sink.addEventListener('keydown', (event) => {
      if (event.isComposing || ['Process', 'Unidentified', 'Dead', 'AltGraph'].includes(event.key)) return;
      if ((event.ctrlKey || event.metaKey) && !event.altKey && event.key.toLowerCase() === 'v') return;
      event.preventDefault();
      event.stopPropagation();
      pressed.set(event.code || event.key, event.key);
      sendInput({ type: 'key', action: 'down', key: event.key });
    });
    sink.addEventListener('keyup', (event) => {
      const code = event.code || event.key;
      const key = pressed.get(code);
      if (key === undefined) return;
      event.preventDefault();
      event.stopPropagation();
      pressed.delete(code);
      sendInput({ type: 'key', action: 'up', key });
    });
    sink.addEventListener('paste', (event) => {
      event.preventDefault();
      releaseKeys((key) => key === 'Control' || key === 'Meta');
      const text = event.clipboardData ? event.clipboardData.getData('text/plain') : '';
      if (text) sendInput({ type: 'text', text });
    });
    sink.addEventListener('compositionend', (event) => {
      if (event.data) sendInput({ type: 'text', text: event.data });
      sink.value = '';
    });
    sink.addEventListener('input', (event) => {
      if (event.isComposing) return;
      if (event.inputType === 'insertText' && event.data) sendInput({ type: 'text', text: event.data });
      else if (event.inputType === 'insertLineBreak') press('Enter');
      else if (event.inputType === 'deleteContentBackward') press('Backspace');
      sink.value = '';
    });
    sink.addEventListener('blur', () => releaseKeys());

    function connect() {
      if (disposed) return;
      let current;
      try {
        current = new WebSocket(options.url);
      } catch {
        setStatus('failed', '连接地址无效');
        return;
      }
      current.binaryType = 'blob';
      socket = current;
      current.onopen = () => {
        openedOnce = true;
      };
      current.onmessage = (event) => {
        if (typeof event.data === 'string') {
          let message;
          try { message = JSON.parse(event.data); } catch { return; }
          receive(message);
        } else {
          draw(event.data).catch(() => {});
        }
      };
      current.onclose = () => {
        if (socket !== current || disposed) return;
        socket = null;
        releaseKeys();
        if (!openedOnce) {
          setStatus('failed', '连不上服务器上的浏览器，请关掉这个窗口后重试');
          return;
        }
        // A dropped connection is retried every second; the browser itself keeps running on the server.
        statusNode.textContent = '连接中断，正在重新连接…';
        reconnectTimer = window.setTimeout(connect, 1000);
      };
    }

    function close() {
      if (disposed) return;
      disposed = true;
      window.clearTimeout(reconnectTimer);
      cancelAnimationFrame(moveFrame);
      window.removeEventListener('resize', layout);
      releaseKeys();
      if (socket) {
        const current = socket;
        socket = null;
        current.close();
      }
      root.remove();
      if (options.onClose) options.onClose();
    }
    closeButton.addEventListener('click', close);

    connect();
    focusSink();
    return { close };
  }

  window.RobinViewer = { open };
})();
