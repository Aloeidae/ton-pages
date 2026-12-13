(function () {
  var activeTab = 'cli';

  var els = {
    domain: document.getElementById('inp-domain'),
    dir: document.getElementById('inp-dir'),
    replicas: document.getElementById('inp-replicas'),
    mode: document.getElementById('inp-mode'),
    owner: document.getElementById('inp-owner'),
    spa: document.getElementById('inp-spa'),
    adnl: document.getElementById('inp-adnl'),
    dry: document.getElementById('inp-dry'),
    output: document.getElementById('code-output'),
    copyBtn: document.getElementById('copy-btn'),
    bagBox: document.getElementById('bag-id-box'),
    bagNote: document.getElementById('bag-origin-note'),
    transportBadge: document.getElementById('transport-badge')
  };

  function clean(val, fallback) {
    var trimmed = (val || '').trim();
    return trimmed || fallback;
  }

  function renderCli() {
    var domain = clean(els.domain.value, 'tonpages.ton');
    var dir = clean(els.dir.value, './site');
    var replicas = Math.max(1, parseInt(els.replicas.value, 10) || 2);
    var mode = els.mode.value;
    var owner = clean(els.owner.value, 'EQD4FPq-PRDieyQKkizFTRtSDyucUIqrj0v_zXJmqaDp6_0t');
    var spa = els.spa.checked;
    var adnl = els.adnl.checked;
    var dry = els.dry.checked;

    var providers = mode === 'ton-storage-provider'
      ? 'ton://provider-1-pubkey,ton://provider-2-pubkey,ton://provider-3-pubkey'
      : 'https://p1.example.ton,https://p2.example.ton,https://p3.example.ton';

    var lines = [
      '# 1. Pack static build into a deterministic TON Storage bag',
      'ton-pages pack --dir ' + dir + ' --out .ton-pages/bag' + (spa ? ' --spa' : ''),
      '',
      '# 2. Preview the exact packed bag locally before pinning',
      'ton-pages preview --bag .ton-pages/bag --listen 127.0.0.1:8080',
      '',
      '# 3. Seed the bag over ADNL/DHT until providers sync',
      'ton-pages seed --bag .ton-pages/bag --until-synced --providers ' + providers,
      '',
      '# 4. Pin, record history, and emit atomic Wallet W5 / TonConnect bundle',
      'ton-pages deploy \\',
      '  --dir ' + dir + ' \\',
      '  --domain ' + domain + ' \\',
      '  --providers ' + providers + ' \\',
      '  --replicas ' + replicas + ' \\'
    ];

    if (mode === 'ton-storage-provider') {
      lines.push('  --owner-address ' + owner + ' \\');
    }
    if (spa) {
      lines.push('  --spa \\');
    }
    if (adnl) {
      lines.push('  --check-adnl \\');
    }
    if (dry) {
      lines.push('  --dry-run \\');
    }
    lines.push('  --tonconnect-link');

    return lines.join('\n');
  }

  function renderAction() {
    var domain = clean(els.domain.value, 'tonpages.ton');
    var dir = clean(els.dir.value, './site');
    var replicas = Math.max(1, parseInt(els.replicas.value, 10) || 2);
    var mode = els.mode.value;
    var spa = els.spa.checked;
    var adnl = els.adnl.checked;
    var dry = els.dry.checked;

    var lines = [
      'name: Deploy to TON Sites',
      '',
      'on:',
      '  push:',
      '    branches: [main]',
      '',
      'jobs:',
      '  deploy:',
      '    runs-on: ubuntu-24.04',
      '    steps:',
      '      - uses: actions/checkout@v4',
      '',
      '      - name: Publish static site to TON Storage',
      '        id: ton',
      '        uses: Aloeidae/ton-pages@v0.2.0',
      '        with:',
      '          dir: ' + dir,
      '          domain: ' + domain,
      '          providers: ${{ secrets.TON_STORAGE_PROVIDERS }}',
      '          replicas: "' + replicas + '"',
      '          spa: "' + (spa ? 'true' : 'false') + '"'
    ];

    if (mode === 'ton-storage-provider') {
      lines.push('          owner-address: ${{ secrets.TON_OWNER_ADDRESS }}');
    }
    if (adnl) {
      lines.push('          check-adnl: "true"');
    }
    if (dry) {
      lines.push('          dry-run: "true"');
    }

    lines.push(
      '',
      '      - name: Print Bag ID and Atomic Bundle',
      '        run: |',
      '          echo "Bag ID: ${{ steps.ton.outputs.bag-id }}"',
      '          echo "DNS Link: ${{ steps.ton.outputs.dns-link }}"',
      '          echo "Storage Contract: ${{ steps.ton.outputs.storage-contract-link }}"'
    );

    return lines.join('\n');
  }

  function updateOutput() {
    els.output.textContent = activeTab === 'cli' ? renderCli() : renderAction();
  }

  function probeLiveBagHeader() {
    fetch('./favicon.svg', { method: 'GET', cache: 'no-store' })
      .then(function (res) {
        var bagId = res.headers.get('X-Ton-Bag-Id') || res.headers.get('X-Bag-Id');
        var host = window.location.hostname || 'local';
        if (bagId) {
          els.bagBox.textContent = bagId;
          els.bagNote.textContent = 'Verified live X-Ton-Bag-Id served from ' + host;
          if (els.transportBadge) {
            els.transportBadge.innerHTML = '<span>BAG</span><span>LIVE</span>';
          }
        } else {
          els.bagBox.textContent = 'Run ton-pages preview or open via .ton gateway to inspect live X-Ton-Bag-Id';
          els.bagNote.textContent = 'Origin: ' + host + ' (direct file/HTTP preview)';
        }
      })
      .catch(function () {
        els.bagBox.textContent = 'Offline static preview (open via ton-pages preview to inspect X-Ton-Bag-Id)';
      });
  }

  var tabBtns = document.querySelectorAll('.tab-btn');
  for (var i = 0; i < tabBtns.length; i++) {
    tabBtns[i].addEventListener('click', function (ev) {
      var target = ev.currentTarget;
      activeTab = target.getAttribute('data-tab') || 'cli';
      for (var j = 0; j < tabBtns.length; j++) {
        tabBtns[j].classList.toggle('is-active', tabBtns[j] === target);
      }
      updateOutput();
    });
  }

  var inputs = [els.domain, els.dir, els.replicas, els.mode, els.owner, els.spa, els.adnl, els.dry];
  for (var k = 0; k < inputs.length; k++) {
    inputs[k].addEventListener('input', updateOutput);
    inputs[k].addEventListener('change', updateOutput);
  }

  els.copyBtn.addEventListener('click', function () {
    var text = els.output.textContent || '';
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () {
        els.copyBtn.textContent = 'Copied';
        setTimeout(function () {
          els.copyBtn.textContent = 'Copy';
        }, 1400);
      });
    }
  });

  updateOutput();
  probeLiveBagHeader();
})();
