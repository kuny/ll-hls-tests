// LL-HLS Laboratory プレイヤー
// 配信元の状態（サーバーが正）とプレイヤーの表示状態（このタブ）を別々に管理する。
'use strict';

(() => {
  const POLL_MS = 1000;          // 状態 API のポーリング
  const JPEG_MS = 1000;          // 静止画表示中の live.jpg 更新
  const PLAY_START_TIMEOUT_MS = 20000;
  const HLS_URL = '/hls/test/index.m3u8';

  const $ = (id) => document.getElementById(id);
  const ui = {
    toggle: $('toggle'), state: $('state'), generation: $('generation'), procs: $('procs'),
    still: $('still'), videoHost: $('videoHost'), badge: $('badge'), message: $('message'),
    mode: $('mode'), snapTime: $('snapTime'), snapNote: $('snapNote'), clock: $('clock'),
    timings: $('timings'), playStats: $('playStats'), play: $('play'), back: $('back'),
    keyframe: $('keyframe'), keyframeInfo: $('keyframeInfo'),
  };

  // ---- 配信元の状態（サーバー） ----
  let server = null;         // 最新の GET /api/experiment
  let serverReachable = true;
  let toggleBusy = false;
  let lastState = null;
  let keyframeDirty = false; // OFF 中にこのタブで選んだ値（次の ON で送る）を保持する

  // ---- 表示状態（このタブ） ----
  // 'jpeg': 静止画 / 'loading': 再生準備中（静止画を表示） / 'video': LL-HLS 再生中
  let view = 'jpeg';
  let player = null;
  let playerToken = 0;       // 古いプレイヤーのイベントを無視するための世代
  let playClickedAt = 0;
  let firstFrameMs = null;
  let message = null;        // {kind, text}
  let snapshotSource = null; // 'live' | 'placeholder'
  let jpegInFlight = false;
  let jpegURL = null;

  const fmtTime = new Intl.DateTimeFormat('ja-JP', {
    timeZone: 'Asia/Tokyo', hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit',
  });
  const fmtClock = new Intl.DateTimeFormat('ja-JP', {
    timeZone: 'Asia/Tokyo', hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit',
    fractionalSecondDigits: 1,
  });

  const streamReady = () => !!server && server.state === 'running' && server.hlsReady;

  // ---------------- 静止画 ----------------
  async function refreshJpeg() {
    if (jpegInFlight) return;
    jpegInFlight = true;
    try {
      const res = await fetch('/live.jpg', { cache: 'no-store' });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      snapshotSource = res.headers.get('X-Snapshot-Source');
      const blob = await res.blob();
      const url = URL.createObjectURL(blob);
      ui.still.src = url;
      if (jpegURL) URL.revokeObjectURL(jpegURL);
      jpegURL = url;
    } catch (e) {
      console.warn('live.jpg', e);
    } finally {
      jpegInFlight = false;
      render();
    }
  }

  setInterval(() => {
    // 静止画表示中（loading 含む）かつ配信元が動いている間だけ更新する
    if (view !== 'video' && server && (server.state === 'starting' || server.state === 'running')) {
      refreshJpeg();
    }
  }, JPEG_MS);

  // ---------------- プレイヤー ----------------
  function startPlayback() {
    if (!streamReady() || view !== 'jpeg') return;
    disposePlayer();
    const token = ++playerToken;
    message = null;
    firstFrameMs = null;

    const el = document.createElement('video-js');
    el.className = 'vjs-default-skin';
    el.setAttribute('playsinline', '');
    ui.videoHost.appendChild(el);

    // Video.js 8.24.2 同梱の VHS 3.x のオプション名（llhls は既定 true だが明示する）
    player = videojs(el, {
      controls: true,
      autoplay: false,
      muted: true,
      preload: 'auto',
      liveui: true,
      fill: true,
      html5: {
        vhs: { llhls: true, overrideNative: !videojs.browser.IS_ANY_SAFARI },
        nativeAudioTracks: false,
        nativeVideoTracks: false,
      },
    });
    view = 'loading';
    playClickedAt = performance.now();

    const p = player;
    p.on('playing', () => {
      if (token !== playerToken) return;
      const show = () => {
        if (token !== playerToken || view === 'video') return;
        if (firstFrameMs === null) firstFrameMs = Math.round(performance.now() - playClickedAt);
        view = 'video';
        render();
      };
      // 実際にフレームが描画されてから動画表示へ切り替える
      const video = p.tech({ IWillNotUseThisInPlaceOfPlayer: true })?.el();
      if (video && typeof video.requestVideoFrameCallback === 'function') {
        video.requestVideoFrameCallback(show);
      } else {
        show();
      }
    });
    p.on('error', () => {
      if (token !== playerToken) return;
      const e = p.error();
      fallbackToJpeg(`動画エラー${e ? ` (code ${e.code}): ${e.message}` : ''}。配信が Running であれば「再生」で再試行できます。`);
    });
    p.src({ src: HLS_URL, type: 'application/x-mpegURL' });
    const pr = p.play();
    if (pr && pr.catch) {
      pr.catch((err) => {
        if (token !== playerToken) return;
        fallbackToJpeg(`再生を開始できませんでした: ${err && err.message ? err.message : err}`);
      });
    }
    setTimeout(() => {
      if (token === playerToken && view === 'loading') {
        fallbackToJpeg('再生開始がタイムアウトしました。「再生」で再試行できます。');
      }
    }, PLAY_START_TIMEOUT_MS);
    render();
  }

  // プレイヤーを破棄して HLS の通信を確実に止める（非表示にするだけでは止まらない）
  function disposePlayer() {
    playerToken++;
    if (player) {
      try { player.dispose(); } catch (e) { console.warn('dispose', e); }
      player = null;
    }
    ui.videoHost.replaceChildren();
  }

  function backToJpeg(msg) {
    disposePlayer();
    view = 'jpeg';
    message = msg || null;
    refreshJpeg();
    render();
  }

  function fallbackToJpeg(text) {
    backToJpeg({ kind: 'error', text });
  }

  // ---------------- 実験トグル ----------------
  async function setExperiment(enabled) {
    toggleBusy = true;
    if (!enabled) backToJpeg(null); // OFF: 先にプレイヤーを止めて静止画へ
    render();
    try {
      const res = await fetch('/api/experiment', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        // ON のときだけキーフレーム間隔を送る（目標 ON 中の変更はサーバーが 409 で拒否する）
        body: JSON.stringify(enabled ? { enabled, keyframeIntervalSec: Number(ui.keyframe.value) } : { enabled }),
        cache: 'no-store',
      });
      const body = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(body.error || `HTTP ${res.status}`);
      if (enabled) keyframeDirty = false;
      applyStatus(body);
    } catch (e) {
      message = { kind: 'error', text: `実験の切り替えに失敗しました: ${e.message}` };
    } finally {
      toggleBusy = false;
      render();
    }
  }

  // ---------------- 状態 API ----------------
  function applyStatus(st) {
    server = st;
    serverReachable = true;
    if (st.state !== lastState) {
      // 状態が変わったら静止画を一度取り直す（停止後の最後の JPEG 等）
      lastState = st.state;
      refreshJpeg();
    }
    // 配信元が再生可能でなくなったら、プレイヤーを破棄して静止画へ
    if (view !== 'jpeg' && !streamReady()) {
      const reason = st.state === 'error' ? '配信異常のため' : '配信が停止したため';
      backToJpeg({ kind: st.state === 'error' ? 'error' : 'info', text: `${reason}静止画に戻りました。` });
    }
  }

  async function poll() {
    try {
      const res = await fetch('/api/experiment', { cache: 'no-store' });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      applyStatus(await res.json());
    } catch (e) {
      serverReachable = false;
      if (view !== 'jpeg') fallbackToJpeg('LiveServer に接続できません。');
    } finally {
      render();
      setTimeout(poll, POLL_MS);
    }
  }

  // ---------------- 描画 ----------------
  function ms(v) { return v == null ? '—' : `${(v / 1000).toFixed(2)}s`; }

  function render() {
    const st = server;
    const state = !serverReachable ? 'unreachable' : (st ? st.state : 'unknown');
    ui.state.textContent = {
      stopped: 'Stopped', starting: 'Starting', running: 'Running', stopping: 'Stopping', error: 'Error',
      unreachable: 'LiveServer 接続不可', unknown: '—',
    }[state] || state;
    ui.state.className = `state state-${state}`;
    ui.generation.textContent = st ? `generation ${st.generation}` : '';
    ui.procs.textContent = st
      ? `FFmpeg A: ${st.publisherRunning ? '稼働' : '停止'} / FFmpeg B: ${st.snapshotRunning ? '稼働' : '停止'} / HLS: ${st.hlsReady ? '準備完了' : '未準備'}`
      : '';

    if (!toggleBusy && st) ui.toggle.checked = st.enabled;
    ui.toggle.disabled = toggleBusy || !st;

    // キーフレーム間隔: 選択肢はサーバーの許容範囲から作る。目標 ON の間は変更不可でサーバー値を表示
    if (st && st.keyframeIntervalRangeSec && ui.keyframe.options.length === 0) {
      const [lo, hi] = st.keyframeIntervalRangeSec;
      for (let k = lo; k <= hi; k++) ui.keyframe.add(new Option(`${k} 秒`, String(k)));
    }
    if (st && (!keyframeDirty || st.enabled)) {
      ui.keyframe.value = String(st.keyframeIntervalSec);
      keyframeDirty = false;
    }
    ui.keyframe.disabled = toggleBusy || !st || st.enabled;
    if (st && st.sessionKeyframeIntervalSec != null) {
      const active = st.state === 'starting' || st.state === 'running';
      ui.keyframeInfo.textContent = `${st.sessionKeyframeIntervalSec} 秒${active ? '' : '（前回のセッション）'}`
        + (!st.enabled && ui.keyframe.value !== String(st.sessionKeyframeIntervalSec) ? ` → 次回 ${ui.keyframe.value} 秒` : '');
    } else {
      ui.keyframeInfo.textContent = st ? `未配信（次回 ${ui.keyframe.value || st.keyframeIntervalSec} 秒）` : '---';
    }

    ui.play.disabled = !streamReady() || view !== 'jpeg';
    ui.back.disabled = view === 'jpeg';
    ui.videoHost.classList.toggle('visible', view === 'video');
    ui.mode.textContent = { jpeg: 'JPEG', loading: 'JPEG（LL-HLS 再生準備中）', video: 'LL-HLS (Video.js)' }[view];

    // 静止画の鮮度
    let badge = null;
    if (view !== 'video') {
      if (snapshotSource === 'placeholder') badge = { cls: 'warn', text: '待機用画像（未配信）' };
      else if (st && st.snapshotCurrentSession) badge = { cls: 'live', text: 'JPEG 更新中' };
      else if (st && st.state === 'starting') badge = { cls: 'warn', text: '準備中・前回の静止画' };
      else if (st) badge = { cls: 'warn', text: '停止中・最新ではありません' };
    }
    ui.badge.hidden = !badge;
    if (badge) { ui.badge.className = `badge ${badge.cls}`; ui.badge.textContent = badge.text; }

    if (st && st.snapshotUpdatedAt) {
      const t = new Date(st.snapshotUpdatedAt);
      const age = Math.max(0, (Date.parse(st.serverTime) - t.getTime()) / 1000);
      ui.snapTime.textContent = `${fmtTime.format(t)} JST`;
      ui.snapNote.textContent = `（${age < 120 ? `${age.toFixed(1)} 秒前` : `${Math.round(age / 60)} 分前`}、ファイル更新時刻${st.snapshotCurrentSession ? '' : '・現セッション以外'}）`;
    } else {
      ui.snapTime.textContent = '---';
      ui.snapNote.textContent = snapshotSource === 'placeholder' ? '（待機用画像）' : '';
    }

    if (st) {
      const t = st.timings || {};
      ui.timings.textContent = `RTSP ${ms(t.rtspReadyMs)} / 初回JPEG ${ms(t.firstSnapshotMs)} / LL-HLS ${ms(t.hlsReadyMs)} / Running ${ms(t.runningMs)}（JPEG試行 ${t.snapshotAttempts || 0}）`;
    }

    // メッセージ: サーバーのエラーを優先
    let msg = message;
    if (st && st.state === 'error' && st.error) {
      msg = { kind: 'error', text: `配信エラー: ${st.error}${st.retryable ? ' — 実験トグルを ON にすると再試行します。' : ''}` };
    } else if (!serverReachable) {
      msg = { kind: 'error', text: 'LiveServer に接続できません。再接続を試行中…' };
    }
    ui.message.hidden = !msg;
    if (msg) { ui.message.className = `message ${msg.kind}`; ui.message.textContent = msg.text; }
  }

  // 再生統計（ライブ端からの遅れ・バッファ）
  setInterval(() => {
    if (!player || view === 'jpeg') {
      ui.playStats.textContent = firstFrameMs != null ? `初回フレーム ${ms(firstFrameMs)}` : '---';
      return;
    }
    try {
      const ct = player.currentTime();
      // liveTracker は seekable 範囲が狭い（7 セグメント ≒ 7 秒）と追跡しないため、seekable 終端を使う
      const sk = player.seekable();
      const behind = sk && sk.length ? sk.end(sk.length - 1) - ct : NaN;
      const buf = player.bufferedEnd() - ct;
      const vhs = player.tech({ IWillNotUseThisInPlaceOfPlayer: true }).vhs;
      const media = vhs && vhs.playlists && vhs.playlists.media();
      const part = media && typeof media.partTargetDuration === 'number' ? `PART ${media.partTargetDuration}s` : 'PART なし';
      ui.playStats.textContent =
        `初回フレーム ${ms(firstFrameMs)} / seekable 終端との差 ${isNaN(behind) ? '—' : behind.toFixed(2) + 's'} / バッファ ${buf.toFixed(2)}s / ${part}`;
    } catch (e) {
      ui.playStats.textContent = '—';
    }
  }, 250);

  // Browser clock（DOM 上の時刻。動画内の焼き込み時刻とは別物）
  const tick = () => { ui.clock.textContent = `${fmtClock.format(new Date())} JST`; requestAnimationFrame(tick); };
  requestAnimationFrame(tick);

  ui.toggle.addEventListener('change', () => setExperiment(ui.toggle.checked));
  ui.keyframe.addEventListener('change', () => { keyframeDirty = true; render(); });
  ui.play.addEventListener('click', startPlayback);
  ui.back.addEventListener('click', () => backToJpeg(null));

  refreshJpeg();
  poll();
})();
