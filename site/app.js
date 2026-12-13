(function () {
  var activeTab = 'cli';

  var els = {
    domain: document.getElementById('inp-domain'),
    dir: document.getElementById('inp-dir'),
    replicas: document.getElementById('inp-replicas'),
    mode: document.getElementById('inp-mode'),
    spa: document.getElementById('inp-spa'),
    adnl: document.getElementById('inp-adnl'),
    output: document.getElementById('code-output'),
    copyBtn: document.getElementById('copy-btn'),
    bagPill: document.getElementById('bag-pill'),
    bagText: document.getElementById('bag-text')
  };

  function clean(val, fallback) {
    var s = (val || '').trim();
    return s || fallback;
  }

  function renderCli() {
    var domain = clean(els.domain.value, 'mysite.ton');
    var dir = clean(els.dir.value, './dist');
    var replicas = Math.max(1, parseInt(els.replicas.value, 10) || 2);
    var native = els.mode.value === 'ton-storage-provider';
    var providers = native
      ? 'auto'
      : 'https://p1.example.ton,https://p2.example.ton';

    var lines = native
      ? [
          '# One-command interactive publish (pack, audit, discover providers, seed, 1-tap TonConnect):',
          'ton-pages publish ' + dir + ' ' + domain + ' --providers auto --replicas ' + replicas + (els.spa.checked ? ' --spa' : ''),
          '',
          '# Or scripted CI deploy:',
          'ton-pages audit ' + dir,
          'ton-pages deploy \\',
          '  --dir ' + dir + ' \\',
          '  --domain ' + domain + ' \\',
          '  --providers auto \\',
          '  --replicas ' + replicas + ' \\',
          '  --owner-address $TON_OWNER_ADDRESS \\'
        ]
      : [
          'ton-pages audit ' + dir,
          'ton-pages pack --dir ' + dir + ' --out .ton-pages/bag' + (els.spa.checked ? ' --spa' : ''),
          'ton-pages deploy \\',
          '  --dir ' + dir + ' \\',
          '  --domain ' + domain + ' \\',
          '  --providers ' + providers + ' \\',
          '  --replicas ' + replicas + ' \\'
        ];
    if (els.spa.checked) {
      lines.push('  --spa \\');
    }
    if (els.adnl.checked) {
      lines.push('  --check-adnl \\');
    }
    lines.push('  --tonconnect-link');
    return lines.join('\n');
  }

  function renderAction() {
    var domain = clean(els.domain.value, 'mysite.ton');
    var dir = clean(els.dir.value, './dist');
    var replicas = Math.max(1, parseInt(els.replicas.value, 10) || 2);
    var native = els.mode.value === 'ton-storage-provider';

    var lines = [
      '- name: Deploy to TON Sites',
      '  uses: Aloeidae/ton-pages@v0.3.0',
      '  with:',
      '    dir: ' + dir,
      '    domain: ' + domain,
      '    providers: ' + (native ? 'auto' : '${{ secrets.TON_STORAGE_PROVIDERS }}'),
      '    replicas: "' + replicas + '"',
      '    spa: "' + (els.spa.checked ? 'true' : 'false') + '"'
    ];

    if (native) {
      lines.push('    owner-address: ${{ secrets.TON_OWNER_ADDRESS }}');
    }
    if (els.adnl.checked) {
      lines.push('    check-adnl: "true"');
    }
    return lines.join('\n');
  }

  function update() {
    els.output.textContent = activeTab === 'cli' ? renderCli() : renderAction();
  }

  function probeBag() {
    fetch('./favicon.svg', { method: 'GET', cache: 'no-store' })
      .then(function (res) {
        var bagId = res.headers.get('X-Ton-Bag-Id') || res.headers.get('X-Bag-Id');
        if (bagId && els.bagPill && els.bagText) {
          els.bagText.textContent = 'Bag ' + bagId.slice(0, 12) + '...' + bagId.slice(-8);
          els.bagPill.title = bagId;
          els.bagPill.hidden = false;
        }
      })
      .catch(function () {});
  }

  var tabs = document.querySelectorAll('.tab-btn');
  for (var i = 0; i < tabs.length; i++) {
    tabs[i].addEventListener('click', function (ev) {
      var btn = ev.currentTarget;
      activeTab = btn.getAttribute('data-tab') || 'cli';
      for (var j = 0; j < tabs.length; j++) {
        tabs[j].classList.toggle('is-active', tabs[j] === btn);
      }
      update();
    });
  }

  var controls = [els.domain, els.dir, els.replicas, els.mode, els.spa, els.adnl];
  for (var k = 0; k < controls.length; k++) {
    controls[k].addEventListener('input', update);
    controls[k].addEventListener('change', update);
  }

  els.copyBtn.addEventListener('click', function () {
    var text = els.output.textContent || '';
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () {
        els.copyBtn.textContent = 'Copied';
        setTimeout(function () {
          els.copyBtn.textContent = 'Copy';
        }, 1200);
      });
    }
  });

  update();
  probeBag();
})();
