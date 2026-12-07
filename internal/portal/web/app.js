/* wanctl 门户
   视觉真源 docs/design/DESIGN.md，这一轮的账本 docs/design/PORTAL-HANDOFF.md。

   后端契约不动：所有 /api/* 调用与旧版逐一对应，只多了一个 /api/pending
   （跨设备聚合待审批）。 */
(function () {
  'use strict';

  var $ = function (s, r) { return (r || document).querySelector(s); };
  var $$ = function (s, r) { return Array.prototype.slice.call((r || document).querySelectorAll(s)); };

  /* 截断要留个记号。门户里三处切字符串都是裸 slice ——「指纹」「来源」这类
     东西被无声地切掉，读者看到的是一串看起来完整的 base64，而它不是。 */
  function cut(s, n) {
    s = '' + (s == null ? '' : s);
    return s.length > n ? s.slice(0, n) + '…' : s;
  }

  function esc(s) {
    return ('' + (s == null ? '' : s)).replace(/[&<>"]/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c];
    });
  }

  /* ── 文案 ────────────────────────────────────────────────────────────
     静态文案挂在 HTML 的 data-en / data-zh 上；这里只放 JS 渲染出来的。
     与官网 site/assets/app.js 同一套机制。 */
  var T = {
    en: {
      never: 'never', justNow: 'just now', min: 'm ago', hour: 'h ago', day: 'd ago',
      offline: 'offline', online: 'online', waiting: 'waiting', shared: 'shared by',
      noDevices: 'No devices yet.',
      firstDevice: 'Install wanctl on a machine, then run it there to bring it in.',
      install: 'Install',
      loading: 'Loading…',
      nothingWaiting: 'Nothing is waiting for you.',
      noneOnDevice: 'Nothing waiting on this device.',
      cantReach: 'Cannot reach this device — it may be offline.',
      cantList: 'Cannot reach the relay, so the device list is unavailable. Nothing has been removed.',
      kind: { exec: 'command', 'exec-elevated': 'ELEVATED command', read: 'read a file', write: 'write a file', logs: 'read the event log' },
      wantsTo: function (d) { return d; },
      from: 'from', cwd: 'in',
      versionUnknown: 'unknown', versionLatest: 'latest', versionUpdate: function (v) { return 'update available: ' + v; },
      kName: 'name', kFP: 'fingerprint', kDevice: 'device', kController: 'controller',
      once: 'Allow once', dir: 'Always here', global: 'Always anywhere', refuse: 'Refuse',
      scopeDir: function (p) { return p ? '(' + p + ')' : ''; },
      scopeGlobal: 'every directory',
      pairing: 'wants to be trusted',
      pairMsg: 'This controller is connecting for the first time. Trust it and it can drive this device.',
      pairAlready: 'This controller is already trusted; nothing to do.',
      trustIt: 'Trust it',
      idChanged: 'This device is not the one we saw before',
      idBody: 'The fingerprint it reports now does not match the one the portal pinned. Reinstalling it, or clearing its config, does this. If you did neither, treat it as an impersonation and investigate.',
      idPinned: 'pinned', idOffered: 'now offering',
      idAccept: 'I reinstalled it — accept',
      idAcceptT: 'Accept the new identity?',
      idAcceptM: 'Run wanctl on that machine and check the fingerprint it prints matches the new one here, then confirm.',
      roConsole: 'Only the owner can answer this.',
      roBanner: function (o) { return 'Shared with you by ' + o + '. Approvals and activity belong to the owner; use the CLI or MCP for what you were granted.'; },
      // 能管的那一台。第一句先说清这是谁的机器 —— 底下这一屏和自己的设备
      // 一模一样，不说的话你会以为在管自己的。
      manageBanner: function (o) { return "You are managing " + o + "'s device. Approvals, trust, rules and mode here are the same ones the owner sees, and apply to everyone using it. Only " + o + ' can rename or unbind it.'; },
      roGuard: 'Shared device, read-only. Ask the owner.',
      allowed: 'Allowed', refused: 'Refused',
      trusted: 'Trusted', refusedPair: 'Refused',
      webConsole: 'this portal', revoke: 'Revoke', remove: 'Remove', del: 'Delete',
      noTrusted: 'No controller is trusted yet.',
      noRules: 'No rules — every request asks you.',
      noLog: 'No activity yet.',
      connected: 'Connected',
      times: function (n) { return ' · ' + n + ' times'; },
      noTokens: 'No tokens yet.',
      noInvites: 'No invites yet.',
      noFriends: 'No friends yet.',
      noACL: 'Nothing shared yet.',
      aclManage: 'Manage',
      aclManageField: 'Let them manage this device',
      aclManageHint: 'Approvals, trusted controllers, rules and mode. Off by default — sharing gives them the use of the device, not a say over it.',
      aclManageOnT: 'Hand over management?',
      aclManageOnM: function (d, g) { return g + ' will answer approvals on ' + d + ', trust and revoke controllers, edit its rules and change its mode. Those are the same ones you see, and they apply to everyone using the device. You can turn this off again at any time.'; },
      aclManageOnYes: 'Hand over',
      noAudit: 'No relay events yet.',
      addRule: 'Add a rule', ruleKind: 'Kind', rulePattern: 'Command or directory',
      rulePlaceholder: 'echo *   or   /data',
      issue: 'Issue', label: 'Label', labelPlaceholder: 'laptop, ci, …',
      expiry: 'Expires in days (0 = never)',
      newInvite: 'New invite', inviteLogin: 'GitHub login',
      invitePlaceholder: 'they are admitted when they sign in with this account',
      inviteNeedLogin: 'Enter the GitHub login to invite.',
      inviteCode: 'code (retired)', invitePre: 'pre-registered', invitePending: 'unused', inviteUsed: 'used by',
      reqWants: 'is asking for access', approve: 'Approve',
      reqOK: 'Approved — that login is now invited.', reqNo: 'Declined.',
      addFriend: 'Add friend', friendNS: "Their username (namespace)", send: 'Send request',
      friendYes: 'friend', friendIn: 'wants to add you', friendOut: 'waiting for them',
      accept: 'Accept', decline: 'Decline', withdraw: 'Withdraw',
      shareDevice: 'Share a device', shareGrantee: 'Grant to', sharePerms: 'Permissions', share: 'Share',
      never2: 'never', revoked: 'revoked', active: 'active', expired: 'expired',
      delegated: 'Temporary device use', allDevices: 'Account access', scoped: 'One command only',
      copied: 'Copied', copy: 'Copy',
      saved: 'Saved', cleared: 'Cleared', sent: 'Test delivered',
      aliasNone: 'no alias',
      // 服务端错误码 → 一句人话。见 errSay。
      eRelay: 'Cannot reach the relay right now.',
      eIdentity: 'This device reported a different identity.',
      eNoDevice: 'That device is not in your namespace.',
      eForbidden: 'You are not allowed to do that.',
      eUnauthorized: 'Your session has expired. Sign in again.',
      eNotFound: 'Not found.',
      eNoUser: 'No such account.',
      eNoFriend: 'That is not one of your friends.',
      eNotFriends: 'You are not friends yet.',
      ePending: 'That invite has not been accepted yet.',
      eDisabled: 'This account has been disabled. Contact the operator.',
      emailNone: 'No address confirmed yet.',
      emailSent: function (a) { return 'Sent. Open the link in the mail to ' + a + '.'; },
      emailDropped: 'Change cancelled. Your address stays as it was.',
      'email-invalid': 'That address does not look right.',
      'email-unchanged': 'That is already your address.',
      'rate-address': 'A link just went to this address. Try again in a few minutes.',
      'rate-identity': 'That is the most links for one day. Try again tomorrow.',
      'mail-failed': "We couldn't send it. Check the address, or try again later.",
      eBadCode: 'That code is not valid.',
      ePairGone: 'That pairing request expired or was already answered. Ask the AI to try again.',
      eRequestGone: 'That request was already answered elsewhere, or it expired. Nothing changed.',
      failedGeneric: 'That did not work.',
      failedCode: 'Failed:',
      aliasTaken: 'Another device already answers to that alias.',
      aliasShadows: 'A device is already called that. An alias may not stand in front of a real name.',
      aliasInvalid: 'An alias is 1 to 40 characters and cannot contain a slash.',
      notifyOff: 'No webhook configured', notifyOn: function (f) { return 'Delivering to ' + f; },
      noAttempts: 'No delivery attempted yet.',
      lastOK: function (w) { return 'Last delivery succeeded (' + w + ')'; },
      lastFail: function (w, e) { return 'Last delivery failed (' + w + '): ' + e; },
      adbOn: 'Connected', adbOnSay: 'Elevated commands run through Wireless debugging.',
      adbNoPort: 'Wireless debugging is off',
      adbNoPortSay: 'Turn it on under Settings → Developer options → Wireless debugging on the phone. Android turns it off on a reboot, when Wi-Fi drops or on another access point; once it is back on, this reconnects without pairing again.',
      adbUnpaired: 'Pairing lapsed',
      adbUnpairedSay: 'Wireless debugging is on but does not accept wanctl\'s key: it was never paired here, or Android revoked the pairing (it does after 7 days unused).',
      adbOff: 'Elevation is off in the app',
      adbOffSay: 'Turn on 提权通道 under Settings → Advanced in the wanctl app on the phone; the connection shows here after that.',
      adbConfirm: 'Waiting for you to allow on the phone',
      adbConfirmSay: 'The phone should be showing "Allow USB debugging?" for wanctl. Tap Allow there; if you do not see it, pair again.',
      adbErr: 'Cannot reach adb',
      adbErrSay: 'adb on the phone did not answer properly. Pair again; if it still fails, send us the details below.',
      adbRepair: 'Pair again', adbPair: 'Pair',
      adbChecking: 'Paired. Checking the connection…',
      phoneOn: 'Approval phone — this one', phoneOff: 'Approval phone — off',
      phoneHint: 'When no portal page is open, requests no rule covers are pushed to this phone and wait up to 3 minutes. Approve one after that and the same command is let through once within 30 minutes.',
      phoneElsewhere: function (d) { return 'Your approval phone is ' + d + '. Switching it on here moves it to this one.'; },
      phoneOnline: 'Online: requests are pushed here and wait up to 3 minutes. The lock screen only says "有 1 个待审批请求"; the command shows after unlock.',
      phoneOffline: 'Not reachable right now: requests are refused at once, as before, until the phone is back.',
      phoneSent: 'A test notification is on its way. If the lock screen does not show it, open wanctl on the phone and turn on lock screen and banners for approvals.',
      ePhoneUnreachable: 'The phone did not answer. Open wanctl on it and wait until it says connected.',
      ePhoneIncapable: 'This device cannot receive approvals. It needs the wanctl Android app, updated to the latest version.',
      notifyDevOn: 'Webhook notifications — on', notifyDevOff: 'Webhook notifications — off',
      removeDevT: 'Remove this device?',
      removeDevM: function (d) { return d + ' leaves your namespace. Running wanctl on that machine again brings it back.'; },
      revokeTrustT: 'Revoke trust?',
      revokeTrustM: 'This controller will not be able to drive the device until it pairs again.',
      removeFriendT: 'Remove this friend?',
      removeFriendM: 'Every device share between you, in both directions, is taken back.',
      revokeInviteT: 'Revoke this invite?', revokeInviteM: 'It can no longer be redeemed.',
      clearNotifyT: 'Clear the webhook?', clearNotifyM: 'The account stops sending notifications. Per-device switches are kept.',
      bypassT: 'Allow everything on this device?',
      bypassM: 'Every command and file operation runs without asking you. Only for machines you trust and have isolated. The whole period is recorded in the audit log.',
      confirm: 'Confirm', current: 'current',
      notSignedIn: 'Not signed in',
      dlLatest: 'latest', dlSource: 'Released on GitHub',
      dlPhone: 'Android phone or tablet',
      dlPhoneSub: 'Install the app — no terminal, no Termux. Open it, sign in, then switch on “Enable wanctl”.',
      dlApk: 'Download the APK',
      dlApkAlt: 'Older or x86 devices:',
      dlDesktop: 'Computers: one line',
      dlDesktopSub: 'The installer carries the release public key and checks the signature, size and SHA-256 before it writes anything.',
      dlJoin: 'Point it at this instance (once; change it later with wanctl config)',
      dlAll: 'All builds',
      pairOwnerOnly: function (o) { return 'This device is shared with you by ' + o + '. Only the owner can add a controller to its allow-list — forward this link to them.'; },
      ok: 'Got it', trustedNow: 'Trusted. Ask the AI to run the command again.',
      telOn: 'Cloud telemetry — on', telOff: 'Cloud telemetry — off',
      telOnHint: 'Uploading sanitized metrics to your own relay while keeping local metrics.jsonl.',
      telOffHint: 'Default OFF. Diagnostics stay local in metrics.jsonl on your device.',
      telUpdated: function (w) { return 'Preference updated: ' + w; },
      telSavedOn: 'Cloud telemetry enabled', telSavedOff: 'Cloud telemetry disabled',
      telEvents: function (n) { return n + ' events in the last 24h'; },
      telEmpty: 'No cloud telemetry events in the last 24h yet.',
      telErr: 'Cannot load telemetry summary right now.',
      telSessFmt: function (tot, ok, err) { return tot + ' (' + ok + ' ok · ' + err + ' err)'; },
      telTxFmt: function (raw, wire, pct, mbps) { return raw + ' raw → ' + wire + ' wire (' + pct + '% saved)' + (mbps ? ' · ' + mbps + ' MB/s' : ''); },
      telDial: 'Dial', telFirstByte: 'First byte', telChunk: 'Chunk'
    },
    zh: {
      never: '从未', justNow: '刚刚', min: ' 分钟前', hour: ' 小时前', day: ' 天前',
      offline: '离线', online: '在线', waiting: '在等你', shared: '来自',
      noDevices: '还没有设备。',
      firstDevice: '在一台机器上装好 wanctl，然后在那儿运行它，它就进来了。',
      install: '下载安装',
      loading: '加载中…',
      nothingWaiting: '没有人在等你。',
      noneOnDevice: '这台设备没有待审批。',
      cantReach: '连不上这台设备，它可能不在线。',
      cantList: '连不上中继，暂时列不出设备。什么都没有丢。',
      kind: { exec: '命令', 'exec-elevated': '提权命令', read: '读取文件', write: '写入文件', logs: '读取事件日志' },
      wantsTo: function (d) { return d; },
      from: '来自', cwd: '工作目录',
      versionUnknown: '未知', versionLatest: '最新', versionUpdate: function (v) { return '可升级到 ' + v; },
      kName: '名称', kFP: '指纹', kDevice: '设备', kController: '控制端',
      once: '允许一次', dir: '这个目录一直允许', global: '所有目录一直允许', refuse: '拒绝',
      scopeDir: function (p) { return p ? '（' + p + '）' : ''; },
      scopeGlobal: '全部目录',
      pairing: '想被信任',
      pairMsg: '这个控制端第一次连接。信任之后它就能控制这台设备。',
      pairAlready: '这个控制端已经被信任了，不用再操作。',
      trustIt: '信任它',
      idChanged: '这台设备跟上次不是同一个了',
      idBody: '它现在报出的指纹，和门户上次记住的对不上。重装过它、或者清过它的配置目录，都会这样；如果你没做过这些，就要当成被冒充来查。',
      idPinned: '门户记住的', idOffered: '现在报出的',
      idAccept: '是我重装的，接受新身份',
      idAcceptT: '接受新的设备身份？',
      idAcceptM: '先到那台机器上跑一次 wanctl，核对它打印的指纹跟这里的新指纹一致，再确认。',
      roConsole: '只有设备主人能回答。',
      roBanner: function (o) { return o + ' 把这台设备共享给你。审批和活动属于设备主人；你被授予的操作请直接用 CLI 或 MCP。'; },
      // 能管的那一台。第一句先说清这是谁的机器 —— 底下这一屏和自己的设备
      // 一模一样，不说的话你会以为在管自己的。
      manageBanner: function (o) { return '你正在管理 ' + o + ' 的设备。这里的审批、信任、规则和模式就是设备主人看到的那一套，对所有使用者一起生效。改名和解绑仍然只有 ' + o + ' 能做。'; },
      roGuard: '共享设备只读，请联系设备主人。',
      allowed: '已允许', refused: '已拒绝',
      trusted: '已信任', refusedPair: '已拒绝',
      webConsole: '本门户', revoke: '撤销', remove: '解除', del: '删除',
      noTrusted: '还没有信任任何控制端。',
      noRules: '还没有规则，每条请求都会问你。',
      noLog: '还没有活动记录。',
      connected: '建立连接',
      times: function (n) { return ' · ' + n + ' 次'; },
      // 设备日志里的裁决是设备写的英文原值；中文界面逐个翻，没见过的原样显示。
      verdicts: {
        'accepted': '已接受', 'accepted:lan': '已接受（局域网直连）',
        'approved': '已批准', 'late-approved': '事后批准',
        'pre-approved': '规则放行', 'bypass': '免审批',
        'remembered:dir': '已批准并记住（本目录）', 'remembered:global': '已批准并记住（全局）',
        'denied': '已拒绝', 'finished': '已结束', 'console': '控制台操作',
        'auto-trust': '自动信任', 'delegation inactive': '委托已失效',
        'workspace access inactive': '工作区授权已失效', 'unsupported-capability': '不支持的操作',
        'rejected:unpaired': '拒绝：未配对', 'rejected:unlabeled': '拒绝：控制端没有标识',
        'rejected:capability': '拒绝：权限不够', 'rejected:delegation': '拒绝：委托无效',
        'rejected:not-console-admin': '拒绝：不是控制台管理员', 'rejected:pairing-full': '拒绝：待配对已满',
        'rejected:session': '拒绝：会话无效', 'rejected:workspace-access': '拒绝：没有工作区授权'
      },
      noTokens: '还没有令牌。',
      noInvites: '还没有邀请。',
      noFriends: '还没有好友。',
      noACL: '还没有共享授权。',
      aclManage: '可管理',
      aclManageField: '让对方管理这台设备',
      aclManageHint: '审批、信任的控制端、规则和模式。默认关闭 —— 共享给出去的是这台机器的使用权，不是它的话事权。',
      aclManageOnT: '把管理权交出去？',
      aclManageOnM: function (d, g) { return g + ' 将可以回答 ' + d + ' 上的审批、信任和撤销控制端、改它的规则、切它的模式。这些就是你自己看到的那一套，对所有使用者一起生效。随时可以再关掉。'; },
      aclManageOnYes: '交出管理权',
      noAudit: '还没有中继事件。',
      addRule: '加一条规则', ruleKind: '类型', rulePattern: '命令或目录',
      rulePlaceholder: 'echo *   或   /data',
      issue: '签发', label: '标签', labelPlaceholder: 'laptop、ci…',
      expiry: '多少天后过期（0 = 永不）',
      newInvite: '新建邀请', inviteLogin: 'GitHub 用户名',
      invitePlaceholder: '对方用这个 GitHub 账号登录即自动获准',
      inviteNeedLogin: '请填写要邀请的 GitHub 用户名。',
      inviteCode: '邀请码（已停用）', invitePre: '已预录', invitePending: '待使用', inviteUsed: '已用于',
      reqWants: '申请访问', approve: '通过',
      reqOK: '已通过 —— 这个登录名现在有邀请了。', reqNo: '已拒绝。',
      addFriend: '加好友', friendNS: '对方的用户名（命名空间）', send: '发送请求',
      friendYes: '好友', friendIn: '想加你为好友', friendOut: '等待对方接受',
      accept: '接受', decline: '拒绝', withdraw: '撤回',
      shareDevice: '共享一台设备', shareGrantee: '授权给', sharePerms: '权限', share: '授权',
      never2: '永不', revoked: '已吊销', active: '有效', expired: '已过期',
      delegated: '临时设备使用权', allDevices: '账号访问权限', scoped: '仅限一条命令',
      copied: '已复制', copy: '复制',
      saved: '已保存', cleared: '已清除', sent: '测试通知已送达',
      aliasNone: '未设置',
      eRelay: '现在连不上中继。',
      eIdentity: '这台设备报出了另一个身份。',
      eNoDevice: '这台设备不在你的命名空间里。',
      eForbidden: '你没有这个权限。',
      eUnauthorized: '登录已过期，请重新登录。',
      eNotFound: '没找到。',
      eNoUser: '没有这个账号。',
      eNoFriend: '这不是你的好友。',
      eNotFriends: '你们还不是好友。',
      ePending: '这条邀请还没被接受。',
      eDisabled: '此账号已停用，请联系运营方。',
      emailNone: '还没有确认过的邮箱。',
      emailSent: function (a) { return '已发送。去 ' + a + ' 点开信里的链接。'; },
      emailDropped: '已取消修改，邮箱保持不变。',
      'email-invalid': '邮箱格式不对。',
      'email-unchanged': '这已经是你现在的邮箱了。',
      'rate-address': '刚给这个地址发过一封，过几分钟再试。',
      'rate-identity': '今天发得太多了，明天再试。',
      'mail-failed': '信没发出去。检查一下地址，或者稍后再试。',
      eBadCode: '这个码不对。',
      ePairGone: '这条配对请求已经过期或被人答过了。让 AI 再试一次。',
      eRequestGone: '这条请求已被处理或已过期，这次操作没有生效。',
      failedGeneric: '没成功。',
      failedCode: '失败：',
      aliasTaken: '这个别名已经指向另一台设备了。',
      aliasShadows: '已经有一台设备叫这个名字。别名不能挡在真名前面。',
      aliasInvalid: '别名 1 到 40 个字符，不能含斜杠。',
      notifyOff: '未配置 webhook', notifyOn: function (f) { return '投递到 ' + f; },
      noAttempts: '还没有投递尝试。',
      lastOK: function (w) { return '最近一次投递成功（' + w + '）'; },
      lastFail: function (w, e) { return '最近一次投递失败（' + w + '）：' + e; },
      adbOn: '已连通', adbOnSay: '提权命令经无线调试执行。',
      adbNoPort: '无线调试没开',
      adbNoPortSay: '在手机「设置 → 开发者选项 → 无线调试」打开它。重启、断开 Wi-Fi 或换了接入点，系统都会关掉它；重新打开后会自动恢复，不用重新配对。',
      adbUnpaired: '配对失效',
      adbUnpairedSay: '无线调试开着，但不认 wanctl 的密钥：这台手机还没配对过，或者配对已被系统撤销（7 天没用会自动撤销）。',
      adbOff: '手机 App 里的提权通道没打开',
      adbOffSay: '在手机 wanctl 的「设置 → 高级设置」打开「提权通道」，这里才会显示连接状态。',
      adbConfirm: '等你在手机上点允许',
      adbConfirmSay: '手机上应该弹出了「允许 USB 调试吗」的授权框，在手机上点允许。没看到就点「重新配对」。',
      adbErr: '连不上 adb',
      adbErrSay: '手机上的 adb 没有正常应答。点「重新配对」再试一次；还不行，把下面的详情发给我们。',
      adbRepair: '重新配对', adbPair: '配对',
      adbChecking: '配对成功，正在确认连接…',
      phoneOn: '审批手机 —— 就是这台', phoneOff: '审批手机 —— 未设置',
      phoneHint: '没开门户页面时，未命中规则的操作会推到这台手机上批，最多等 3 分钟。过了 3 分钟再点允许，同一条命令 30 分钟内放行一次。',
      phoneElsewhere: function (d) { return '现在的审批手机是 ' + d + '，在这里打开会改成这台。'; },
      phoneOnline: '在线：请求会推到这台手机，最多等 3 分钟。锁屏上只显示「有 1 个待审批请求」，解锁后才看得到命令。',
      phoneOffline: '现在连不上：手机回来之前，请求照旧立即拒绝。',
      phoneSent: '已向手机发了一条测试提醒。锁屏上看不到的话，在手机上打开 wanctl，按提示打开待审批通知的锁屏和横幅。',
      ePhoneUnreachable: '手机没有响应。先在手机上打开 wanctl，等它显示已连接。',
      ePhoneIncapable: '这台设备收不了审批提醒：要装 wanctl 安卓 app，并更新到最新版。',
      notifyDevOn: 'Webhook 通知 —— 已开启', notifyDevOff: 'Webhook 通知 —— 已关闭',
      removeDevT: '解除这台设备？',
      removeDevM: function (d) { return d + ' 会离开你的命名空间。在那台机器上重新运行 wanctl 可再次纳管。'; },
      revokeTrustT: '撤销信任？',
      revokeTrustM: '这个控制端将无法再控制本设备，除非重新配对。',
      removeFriendT: '删除这个好友？',
      removeFriendM: '你们之间双向的设备共享会全部收回。',
      revokeInviteT: '撤销这个邀请？', revokeInviteM: '它将不能再被兑换。',
      clearNotifyT: '清除 webhook 配置？', clearNotifyM: '账号将停止发送通知，每台设备的开关保留。',
      bypassT: '这台设备全放行？',
      bypassM: '所有命令和文件操作都会自动放行、不再问你。只给可信且已隔离的机器用。这段时间会一直记进审计。',
      confirm: '确定', current: '当前版本',
      notSignedIn: '未登录',
      dlLatest: '最新', dlSource: '发布源 GitHub',
      dlPhone: '安卓手机 / 平板',
      dlPhoneSub: '装这个 App 就行，不需要终端、不需要 Termux。装好打开，点登录，再打开「启用 wanctl」。',
      dlApk: '下载 APK',
      dlApkAlt: '老机器或 x86 设备：',
      dlDesktop: '电脑：一行装好',
      dlDesktopSub: '安装脚本自带发布公钥，落盘前核对签名、大小和 SHA-256，核不上就不装。',
      dlJoin: '装完接入这个实例（一次配置，之后 wanctl config 随时改）',
      dlAll: '全部构建产物',
      pairOwnerOnly: function (o) { return '这台设备是 ' + o + ' 共享给你的。把新控制端加进白名单只能由设备主人来做 —— 请把这条链接原样转给 ta。'; },
      ok: '知道了', trustedNow: '已信任。回去让 AI 再跑一次命令。',
      telOn: '云端遥测 —— 已开启', telOff: '云端遥测 —— 已关闭',
      telOnHint: '正在向你自己的中继上传脱敏指标，同时保留本机 metrics.jsonl。',
      telOffHint: '默认关闭。诊断数据仅保存在本机 metrics.jsonl 中。',
      telUpdated: function (w) { return '偏好更新时间：' + w; },
      telSavedOn: '已开启云端遥测', telSavedOff: '已关闭云端遥测',
      telEvents: function (n) { return '近 24 小时共 ' + n + ' 条事件'; },
      telEmpty: '近 24 小时暂无云端遥测事件。',
      telErr: '暂时无法加载遥测摘要。',
      telSessFmt: function (tot, ok, err) { return tot + '（' + ok + ' 成功 · ' + err + ' 失败）'; },
      telTxFmt: function (raw, wire, pct, mbps) { return '原始 ' + raw + ' → 传输 ' + wire + '（节省 ' + pct + '%）' + (mbps ? ' · ' + mbps + ' MB/s' : ''); },
      telDial: '建连', telFirstByte: '首字节', telChunk: '分块'
    }
  };

  var lang = 'en';
  var t = function () { return T[lang]; };

  function applyLang(l) {
    lang = l;
    document.documentElement.lang = l === 'zh' ? 'zh-CN' : 'en';
    $('#lang').textContent = l === 'en' ? '中文' : 'EN';
    $$('[data-en]').forEach(function (el) {
      var v = el.getAttribute('data-' + l);
      if (v != null) el.innerHTML = v;
    });
    $$('[data-lbl-en]').forEach(function (el) {
      el.setAttribute('aria-label', el.getAttribute('data-lbl-' + l));
    });
    try { localStorage.setItem('wanctl.lang', l); } catch (_) {}
    repaint();
    // 活动日志不在 repaint() 里：用手上那份重画，裁决和「建立连接」跟着换语言。
    if (shownLog) paintLog(shownLog);
    // <th> 的文字刚换过，格子上的列名要跟着换 —— repaint() 只重画一部分表，
    // 活动日志那张就不在里面。
    relabel();
  }

  /* ── 时间 ────────────────────────────────────────────────────────── */
  function ago(v) {
    if (!v) return t().never;
    var d = new Date(v);
    if (isNaN(d)) return esc(v);
    var s = (Date.now() - d.getTime()) / 1000;
    if (s < 60) return t().justNow;
    if (s < 3600) return Math.floor(s / 60) + t().min;
    if (s < 86400) return Math.floor(s / 3600) + t().hour;
    if (s < 2592000) return Math.floor(s / 86400) + t().day;
    return d.toLocaleDateString();
  }
  /* 绝对时间统一成 2026-08-26 16:14。toLocaleString 会按浏览器地区给出
     8/26/2026, 4:14:35 PM 那样的串：秒是噪声，日月顺序还随地区变，
     而这些数字常常要跟日志或别人的截图对齐。 */
  function pad(n) { return ('0' + n).slice(-2); }
  function fmt(v) {
    if (!v) return '—';
    var d = new Date(v);
    if (isNaN(d)) return esc(v);
    return d.getFullYear() + '-' + pad(d.getMonth() + 1) + '-' + pad(d.getDate()) +
      ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes());
  }
  function day(v) {
    if (!v) return '—';
    var d = new Date(v);
    return isNaN(d) ? esc(v) : d.getFullYear() + '-' + pad(d.getMonth() + 1) + '-' + pad(d.getDate());
  }
  function clock(v) {
    var d = new Date(v);
    if (!v || isNaN(d)) return '';
    var s = Math.max(0, Math.floor((Date.now() - d.getTime()) / 1000));
    return Math.floor(s / 60) + ':' + ('0' + (s % 60)).slice(-2);
  }

  /* ── HTTP ────────────────────────────────────────────────────────── */
  function httpErr(status, text) {
    var e = new Error(text || status);
    e.status = status;
    try { e.data = JSON.parse(text); } catch (_) {}
    return e;
  }
  function jget(u) {
    return fetch(u).then(function (r) {
      if (!r.ok) return r.text().then(function (x) { throw httpErr(r.status, x); });
      return r.json();
    });
  }
  function csrf() {
    var p = document.cookie.split('; ').find(function (x) { return x.indexOf('wanctl_csrf=') === 0; });
    return p ? decodeURIComponent(p.slice(p.indexOf('=') + 1)) : '';
  }
  function jpost(u, b) {
    return fetch(u, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf() },
      body: JSON.stringify(b || {})
    }).then(function (r) {
      if (!r.ok) return r.text().then(function (x) { throw httpErr(r.status, x); });
      return r;
    });
  }

  /* ── toast ──────────────────────────────────────────────────────────
     反馈只有这一套。以前顶上还挂着一条 6 秒的错误条，两套机制做同一件事。 */
  var toastT;
  /* code 是可选的：认不出来的服务端错误码原样显示，但用等宽排，
     并且只显示码本身 —— 不显示装它的那层 JSON、也不显示 HTTP 状态。 */
  function toast(msg, bad, code) {
    var el = $('#toast');
    el.className = 'toast' + (bad ? ' no' : '');
    el.textContent = msg;
    if (code) {
      var c = document.createElement('code');
      c.textContent = code;
      el.appendChild(c);
    }
    requestAnimationFrame(function () { el.classList.add('show'); });
    clearTimeout(toastT);
    toastT = setTimeout(function () { el.classList.remove('show'); }, bad ? 4200 : 2200);
  }
  /* 服务端的错误体有三种形状，三种都不该原样端到人脸上：
       · 门户自己写的 JSON     {"error":"device_identity_changed",…}
       · 中继透传的一个裸 token  forbidden · alias_taken · no-such-user
       · http.Error 的一句纯文本 "relay unreachable: dial tcp 10.0.0.1:8080…"
     以前 oops 直接把整段拼进 toast，于是「连不上中继」这一屏上，人看到的是
     一串带花括号的 JSON（或者一句 Go 的拨号错误）。 */
  var errSay = {
    relay_unreachable: 'eRelay',
    device_identity_changed: 'eIdentity',
    device_not_found: 'eNoDevice',
    alias_taken: 'aliasTaken',
    alias_shadows_device: 'aliasShadows',
    alias_invalid: 'aliasInvalid',
    forbidden: 'eForbidden',
    unauthorized: 'eUnauthorized',
    not_found: 'eNotFound',
    bad_verification_code: 'eBadCode',
    pairing_gone: 'ePairGone',
    request_gone: 'eRequestGone',
    approval_phone_unreachable: 'ePhoneUnreachable',
    approval_phone_incapable: 'ePhoneIncapable',
    'no-such-user': 'eNoUser',
    'no-such-friend': 'eNoFriend',
    'not-friends': 'eNotFriends',
    'invalid-friend': 'eNotFriends',
    'pending-invite': 'ePending',
    'account-disabled': 'eDisabled',
    'email-invalid': 'email-invalid',
    'email-unchanged': 'email-unchanged',
    'rate-address': 'rate-address',
    'rate-identity': 'rate-identity',
    'mail-failed': 'mail-failed'
  };

  function errCode(e) {
    if (e && e.data && typeof e.data.error === 'string') return e.data.error;
    var s = ('' + ((e && e.message) || '')).trim();
    // 「relay unreachable」后面跟的是 Go 的拨号错误原文，对人没有信息。
    if (/^relay unreachable\b/i.test(s)) return 'relay_unreachable';
    // 只有单个 token 才可能是错误码；一整句话不是，把它当码显示更糟。
    return /^[A-Za-z][A-Za-z0-9_.-]{0,48}$/.test(s) ? s : '';
  }

  function oops(e) {
    var code = errCode(e);
    var k = errSay[code];
    if (k) return toast(t()[k], true);
    if (code) return toast(t().failedCode, true, code);
    toast(t().failedGeneric, true);
  }

  /* ── 表 ──────────────────────────────────────────────────────────────
     手机上表头那一行不在了（每行竖着排，见 app.css 的 640 断点），所以每个
     格子得自己带上它的列名。标签从表自己的 <th> 里取，不另开一份字典 ——
     两份就会漂，而这些列名是双语的、跟着 data-en/data-zh 走。

     顺带给有表头的表打上 .stack：下载表没有表头（平台 + 文件名，不需要），
     它不参与竖排。 */
  function relabel() {
    $$('table').forEach(function (tb) {
      var ths = $$('thead th', tb).map(function (h) { return (h.textContent || '').trim(); });
      tb.classList.toggle('stack', ths.length > 0);
      $$('tbody tr', tb).forEach(function (tr) {
        $$('td', tr).forEach(function (td, i) {
          var h = ths[i] || '';
          if (h && !td.hasAttribute('colspan')) td.setAttribute('data-l', h);
          else td.removeAttribute('data-l');
        });
      });
    });
  }

  /* ── 确认 / 表单 ─────────────────────────────────────────────────── */
  function confirmBox(title, msg, okLabel) {
    return new Promise(function (res) {
      var ov = $('#ask');
      $('#askT').textContent = title;
      $('#askM').textContent = msg;
      $('#askYes').textContent = okLabel || t().confirm;
      ov.classList.add('show');
      function done(v) {
        ov.classList.remove('show');
        $('#askYes').onclick = $('#askNo').onclick = ov.onclick = null;
        document.onkeydown = null;
        res(v);
      }
      $('#askYes').onclick = function () { done(true); };
      $('#askNo').onclick = function () { done(false); };
      ov.onclick = function (e) { if (e.target === ov) done(false); };
      document.onkeydown = function (e) { if (e.key === 'Escape') done(false); };
    });
  }
  function formBox(title, okLabel, fields) {
    return new Promise(function (res) {
      var ov = $('#form');
      $('#formT').textContent = title;
      $('#formYes').textContent = okLabel;
      $('#formF').innerHTML = fields.map(function (f) {
        // 勾选项自己带标签（.check 把方框和字排成一行），所以它不套 .field 的
        // 「标签在上、控件在下」那一层 —— 那样会把一句话拆成两行读。
        if (f.check) {
          return '<label class="check"><input type="checkbox" data-k="' + f.key + '"' +
            (f.value ? ' checked' : '') + '><span>' + esc(f.label) + '</span></label>' +
            (f.hint ? '<p class="tcap">' + esc(f.hint) + '</p>' : '');
        }
        var input = f.options
          ? '<select data-k="' + f.key + '">' + f.options.map(function (o) {
              return '<option value="' + esc(typeof o === 'string' ? o : o.value) + '">' + esc(typeof o === 'string' ? o : o.label) + '</option>';
            }).join('') + '</select>'
          : '<input data-k="' + f.key + '" type="' + (f.type || 'text') + '" placeholder="' + esc(f.hint || '') + '"' + (f.min != null ? ' min="' + f.min + '"' : '') + '>';
        return '<div class="field"><label>' + esc(f.label) + '</label>' + input + '</div>';
      }).join('');
      ov.classList.add('show');
      var first = $('input,select', $('#formF'));
      if (first) setTimeout(function () { first.focus(); }, 60);
      function done(v) {
        ov.classList.remove('show');
        $('#formYes').onclick = $('#formNo').onclick = ov.onclick = null;
        document.onkeydown = null;
        res(v);
      }
      $('#formYes').onclick = function () {
        var v = {};
        $$('[data-k]', $('#formF')).forEach(function (el) {
          v[el.dataset.k] = el.type === 'checkbox' ? el.checked : ('' + el.value).trim();
        });
        done(v);
      };
      $('#formNo').onclick = function () { done(null); };
      ov.onclick = function (e) { if (e.target === ov) done(null); };
      document.onkeydown = function (e) { if (e.key === 'Escape') done(null); };
    });
  }

  /* ── 命令排版 ────────────────────────────────────────────────────────
     浏览器允许在连字符后折行，`--epochs` 会被断成 `--` / `epochs`，读起来
     像两个参数。每个 token 各自 nowrap；只有超过 16 字的长 token 才放开
     内部折行，否则一条长路径会把整块撑出去。 */
  var DANGER = /^(rm|rmdir|dd|mkfs\S*|shutdown|reboot|halt|poweroff|kill|killall|pkill|chmod|chown|chgrp|truncate|format|del|fdisk|wipefs)$/;
  function cmdHTML(c) {
    c = '' + (c || '');
    if (!c) return '<span class="dim">—</span>';
    return c.split(/(\s+)/).map(function (tok, i) {
      if (/^\s+$/.test(tok)) return tok;
      var cls = 'tok' + (tok.length > 16 ? ' split' : '');
      if (i === 0 && DANGER.test(tok)) cls += ' rm';
      return '<span class="' + cls + '">' + esc(tok) + '</span>';
    }).join('');
  }

  /* ── 待审批：门户的主体 ──────────────────────────────────────────────
     一个组件，两处挂载：主屏顶部（跨设备聚合）与设备下钻的待审批页
     （过滤到这一台）。 */
  function askCard(p, dev, readOnly, hideHost) {
    // 提权命令也是命令：卡片要把命令本身画出来，否则待审批里只剩一个 '—'，
    // 人没法批（issue #71）。
    var isExec = p.kind === 'exec' || p.kind === 'exec-elevated';
    var kv = '<dt>' + esc(t().from) + '</dt><dd>' + esc(cut(p.peer || '—', 40)) + '</dd>';
    if (p.cwd) kv += '<dt>' + esc(t().cwd) + '</dt><dd>' + esc(p.cwd) + '</dd>';
    // 层级按后果排。三个次级动作等重，作用域写在标签旁边让后果看得见。
    var acts = readOnly
      ? '<span class="dim">' + esc(t().roConsole) + '</span>'
      : '<button class="btn" data-v="y">' + esc(t().once) + '</button>' +
        '<button class="btn soft" data-v="a">' + esc(t().dir) +
          '<span class="scope">' + esc(t().scopeDir(p.cwd)) + '</span></button>' +
        '<button class="btn soft" data-v="g">' + esc(t().global) + '</button>' +
        '<button class="btn soft spacer" data-v="n">' + esc(t().refuse) + '</button>';
    var dn = devName(dev);
    return '<div class="ask" data-pid="' + esc(p.id) + '" data-dev="' + esc(dev) + '">' +
      '<div class="head">' +
        (hideHost ? '' : '<span class="host">' + esc(dn.label) + realHTML(dn) + '</span>') +
        '<span class="what">' + esc(t().kind[p.kind] || p.kind) + '</span>' +
        '<span class="wait" data-since="' + esc(p.created || '') + '">' + esc(clock(p.created)) + '</span></div>' +
      '<div class="body"><p class="cmd">' + (isExec ? cmdHTML(p.cmd) : esc(p.path || '—')) + '</p>' +
        '<dl class="kv">' + kv + '</dl></div>' +
      '<div class="acts">' + acts + '</div></div>';
  }

  function pairCard(pr, dev, readOnly, hideHost) {
    var kv = '';
    if (pr.name) kv += '<dt>' + esc(t().kName) + '</dt><dd>' + esc(pr.name) + '</dd>';
    kv += '<dt>' + esc(t().kFP) + '</dt><dd>' + esc(pr.fp || '') + '</dd>';
    var acts = readOnly
      ? '<span class="dim">' + esc(t().roConsole) + '</span>'
      : '<button class="btn" data-pv="y">' + esc(t().trustIt) + '</button>' +
        '<button class="btn soft spacer" data-pv="n">' + esc(t().refuse) + '</button>';
    var dn = devName(dev);
    return '<div class="ask" data-fp="' + esc(pr.fp) + '" data-dev="' + esc(dev) + '">' +
      '<div class="head"><span class="host">' + esc(pr.label || pr.name || '—') + '</span>' +
        '<span class="what">' + esc(t().pairing) +
          (hideHost ? '' : ' · ' + esc(dn.label) + realHTML(dn)) + '</span>' +
        '<span class="wait" data-since="' + esc(pr.created || '') + '">' + esc(clock(pr.created)) + '</span></div>' +
      '<div class="body"><p class="cmd" style="font-family:inherit">' + esc(t().pairMsg) + '</p>' +
        '<dl class="kv">' + kv + '</dl></div>' +
      '<div class="acts">' + acts + '</div></div>';
  }

  function bindAsks(root) {
    $$('.ask', root).forEach(function (el) {
      $$('.btn[data-v]', el).forEach(function (b) {
        b.onclick = function () { decide(el.dataset.dev, el.dataset.pid, b.dataset.v, el); };
      });
      $$('.btn[data-pv]', el).forEach(function (b) {
        b.onclick = function () { pairDecide(el.dataset.dev, el.dataset.fp, b.dataset.pv, el); };
      });
    });
  }

  function decide(dev, id, v, el) {
    if (adminGuard(dev)) return;
    jpost('/api/devices/decide', { device: dev, id: id, verdict: v }).then(function () {
      if (el) el.classList.add('gone');
      toast(v === 'n' ? t().refused : t().allowed, v === 'n');
      setTimeout(refreshAsks, 340);
    }).catch(function (e) {
      // 404 request_gone：审批手机或别处先答了，这张卡已经作废，重读一遍。
      oops(e);
      setTimeout(refreshAsks, 340);
    });
  }
  function pairDecide(dev, fp, v, el) {
    if (adminGuard(dev)) return;
    jpost('/api/devices/pair', { device: dev, fp: fp, verdict: v }).then(function () {
      if (el) el.classList.add('gone');
      toast(v === 'n' ? t().refusedPair : t().trusted, v === 'n');
      setTimeout(refreshAsks, 340);
    }).catch(function (e) {
      // 失败的那一路也要再读一遍。这张卡是一份快照，而它刚刚被证明是过期的
      // （404 pairing_gone）：不重读，人就只拿到一句话，那张已经作废的卡还
      // 留在屏幕上等着被再点一次（issue #79）。
      oops(e);
      setTimeout(refreshAsks, 340);
    });
  }

  /* 秒表每秒跳一次。它是真的 —— `wanctl exec` 就阻塞在那儿等人回答。 */
  setInterval(function () {
    $$('.ask .wait[data-since]').forEach(function (el) {
      var s = el.getAttribute('data-since');
      if (s) el.textContent = clock(s);
    });
  }, 1000);

  /* ── 设备 ────────────────────────────────────────────────────────── */
  // name -> {shared, owner, manage}；自有设备优先（与后端 requireDevice 一致）。
  // manage 只对共享设备有意义：使用权是无条件继承的，而「能不能管这台机器」
  // （审批、信任与规则、模式）是每一份共享授权上的一个开关，默认关。
  var devMeta = {};
  var devices = [];
  var me = null;

  /* 一台设备在门户里只有一种叫法：别名当显示名，机器自己报的那个名字跟在旁边。
     设备卡、设备页标题、聚合待审批、设备待审批四处都从这里取 —— 各写各的就会各漂各的。 */
  function devName(name) {
    var a = aliasOf(name), row = devRow(name);
    var label = (row && row.display_name) || name;
    var shown = a || label;
    var duplicate = devices.filter(function (x) { return (x.alias || x.display_name || x.name) === shown; }).length > 1;
    var detail = a ? label : '';
    if (duplicate && row && row.device_id) detail = (detail ? detail + ' · ' : '') + row.device_id.slice(0, 8);
    return { label: shown, real: detail };
  }
  function realHTML(d) { return d.real ? '<span class="real">' + esc(d.real) + '</span>' : ''; }

  // 这台机器的控制面 —— 审批、配对、信任与规则、模式、活动 —— 归谁。
  // 自己的设备当然归自己；共享来的设备只有在那份授权带着 manage 时才归你。
  // 与后端 requireConsoleAdmin 同一个判据，前端只是别把点不动的按钮画出来。
  function mayAdminister(dev) {
    var m = devMeta[dev];
    if (!m) return false;
    return !m.shared || m.manage === true;
  }

  // 控制面动作的门。挡住的是「这台设备的主人没把管理权给你」。
  function adminGuard(dev) {
    if (mayAdminister(dev)) return false;
    toast(t().roGuard, true);
    return true;
  }

  // 属主动作的门。别名、解绑、通知、ADB 配对是设备主人的东西，
  // 不是这台机器的控制面 —— 拿到 manage 也够不着它们（后端 requireOwnedConsole
  // 同样拦着）。所以这一道只看「是不是你的设备」，不看 manage。
  function roGuard(dev) {
    var m = devMeta[dev];
    if (m && m.shared) { toast(t().roGuard, true); return true; }
    return false;
  }

  function noteDevices(xs) {
    devices = xs || [];
    devMeta = {};
    devices.forEach(function (x) {
      var sh = x.shared === true;
      if (!(x.name in devMeta) || !sh) {
        devMeta[x.name] = { shared: sh, owner: x.owner || '', manage: x.manage === true };
      }
    });
  }

  var waitCount = {};   // device -> 待审批条数，用于设备卡上的角标
  var latestWanctlVersion = '';
  var deviceListVersion = 0;
  var devLoadFailed = false;   // 上一次拉设备清单失败了吗（空清单和拉不到是两回事）

  function renderDevices() {
    var xs = devices;
    // 拉不到清单 ≠ 一台都没有。这两种「空」以前渲染成同一屏：loadDevices 的
    // catch 先写上「连不上」，紧接着 refreshAsks → renderDevices 看见空数组，
    // 把它换成了「装好 wanctl，然后在那儿运行它」—— 一次中继抖动于是长得像
    // 「你的设备都没了，从头装一台吧」。
    if (!xs.length && devLoadFailed) {
      $('#onboard').hidden = true;
      $('#grid').innerHTML = '<div class="blank">' + esc(t().cantList) + '</div>';
      return;
    }
    $('#onboard').hidden = xs.length > 0;
    if (!xs.length) {
      $('#onboard').innerHTML = '<div class="onboard"><p>' + esc(t().firstDevice) + '</p>' +
        '<button class="btn" id="obGo">' + esc(t().install) + '</button></div>';
      $('#obGo').onclick = function () { go('settings/downloads'); };
      $('#grid').innerHTML = '';
      return;
    }
    $('#grid').innerHTML = xs.map(function (x) {
      var on = x.online;
      var n = waitCount[x.name] || 0;
      var d = devName(x.name);
      var name = x.ambiguous ? (d.label + ' · ' + (x.owner || '')) : d.label;
      return '<button class="dev' + (on ? '' : ' offline') + '" data-dev="' + esc(x.name) + '">' +
        '<span class="nm"><span class="dot' + (on ? '' : ' off') + '"></span>' + esc(name) +
          (n ? '<span class="badge waiting">' + n + ' ' + esc(t().waiting) + '</span>' : '') + '</span>' +
        // 别名是显示名，不是替身：机器自己报的名字始终在旁边。
        realHTML(d) +
        (x.wanctl_status === 'behind' && latestWanctlVersion ? '<span class="seen">' + esc(t().versionUpdate(latestWanctlVersion)) + '</span>' : '') +
        // 「最近」只在离线时出现：在线设备这一行永远是「刚刚」，等于空转。
        (on ? '' : '<span class="seen">' + esc(t().offline) + ' · ' + esc(ago(x.last_seen)) + '</span>') +
        (x.shared ? '<span class="shared">' + esc(t().shared) + ' ' + esc(x.owner || '—') +
          (x.perms ? ' · ' + esc(x.perms) : '') + '</span>' : '') +
        '</button>';
    }).join('');
    $$('#grid .dev').forEach(function (c) {
      c.onclick = function () { openDevice(c.dataset.dev); };
    });
  }

  function loadDevices() {
    var version = ++deviceListVersion;
    return jget('/api/devices').then(function (d) {
      if (version !== deviceListVersion) return;
      devLoadFailed = false;
      latestWanctlVersion = d.latest_wanctl_version || '';
      noteDevices(d.devices);
      renderDevices();
      // route() can beat this request: setting a hash while the page is still
      // loading queues a hashchange that fires as soon as the listener exists.
      // The device screen is then already up, drawn from an empty list — and an
      // alias field showing "" for a device that has one would wipe that alias
      // on the next Save.
      //
      // 名字和别名以前是这里唯一补的两样，可那一刻空着的不止它们：devMeta 空
      // 着，于是一台共享设备被当成自己的画完 —— 齿轮在、模式能点、横幅没有、
      // 指纹空着，而且再也不会自己好（issue #48）。门禁整套重算一遍，
      // 该开的控制台补开，该只读的补上那句话。
      if (cur) {
        paintDeviceName(cur);
        $('#dsAliasIn').value = aliasOf(cur);
        if (applyDeviceGating(cur)) {
          startConsole(cur);
        } else {
          showReadOnlyConsole();
          // 清单迟到时这一屏可能停在待审批上，而那一页刚刚被藏起来了。
          if ($('.tab[data-tab="asks"]').classList.contains('on')) selTab('log');
        }
      }
    }).catch(function (e) {
      if (version !== deviceListVersion) return;
      oops(e);
      devLoadFailed = true;
      renderDevices();
    });
  }

  /* ── 跨设备聚合待审批 ────────────────────────────────────────────────
     打开门户第一眼该是「有没有人在等我」，不是「我有几台机器」。
     服务端做扇出：门户本来就为每台在线设备维持着 deviceConn，
     从浏览器打 N 个请求是白费一轮往返。 */
  function refreshAsks() {
    if (cur) return renderConsole();
    return jget('/api/pending').then(function (d) {
      var items = (d.items || []).filter(function (item) { return devices.some(function (device) { return device.name === item.device; }); });
      waitCount = {};
      items.forEach(function (i) { waitCount[i.device] = (waitCount[i.device] || 0) + 1; });
      $('#asks').innerHTML = items.map(function (i) {
        var ro = !mayAdminister(i.device);
        return i.fp ? pairCard(i, i.device, ro) : askCard(i, i.device, ro);
      }).join('');
      bindAsks($('#asks'));
      renderDevices();
    }).catch(function () { /* 瞬时失败下轮再来，不要在页面上闪一条错误 */ });
  }

  /* ── 设备下钻 ────────────────────────────────────────────────────── */
  var installStates = {}, installPolling = false;
  var cur = null, pollGen = 0, curMode = 'normal';

  function devRow(name) { return devices.filter(function (x) { return x.name === name; })[0]; }
  function aliasOf(name) { var d = devRow(name); return (d && d.alias) || ''; }

  function paintDeviceName(name) {
    var d = devName(name);
    $('#dName').textContent = d.label;
    $('#dReal').textContent = d.real;
    $('#dReal').hidden = !d.real;
  }

  function paintDeviceVersions(d) {
    var installed = d.wanctl_version || t().versionUnknown;
    var status = '';
    if (d.wanctl_status === 'latest') status = t().versionLatest;
    if (d.wanctl_status === 'behind' && latestWanctlVersion) status = t().versionUpdate(latestWanctlVersion);
    $('#dWanctlVersion').textContent = installed + (status ? ' · ' + status : '');
    var owner = !!d.name && !d.shared && (!d.owner || me && d.owner === me.namespace);
    var state = installStates[cur] || {};
    var windows = !!d.opencu_version || (consoleFor === cur && lastState && lastState.info && lastState.info.platform === 'windows');
    var openVersion = state.package === 'opencu' && state.stage === 'done' ? state.version : d.opencu_version;
    $('#dOpenCURow').hidden = !(d.opencu_version || (owner && windows));
    $('#dOpenCUVersion').textContent = openVersion || (owner && windows ? (lang === 'zh' ? '未安装' : 'not installed') : '');
    $('#dUpgrade').hidden = !owner;
    $('#dOpenCUInstall').hidden = !owner || !windows;
    $('#dOpenCUInstall').textContent = openVersion ? (lang === 'zh' ? '更新到最新版' : 'Update to latest') : (lang === 'zh' ? '安装' : 'Install');
    var active = state.stage === 'downloading' || state.stage === 'installing';
    $('#dUpgrade').disabled = $('#dOpenCUInstall').disabled = !d.online || active;
    $('#dInstallHint').hidden = !owner || !!d.online;
    $('#dInstallHint').textContent = lang === 'zh' ? '设备离线，上线后即可安装。' : 'Device offline. Install when it is back online.';
    $('#dInstallProgress').hidden = !owner || !state.stage;
    var stages = lang === 'zh' ? {downloading:'正在下载', installing:'正在安装', done:'已完成', failed:'失败'} : {downloading:'Downloading', installing:'Installing', done:'Done', failed:'Failed'};
    $('#dInstallProgress').textContent = state.stage ? (state.package === 'opencu' ? 'OpenCU' : state.package) + ' · ' + stages[state.stage] + (state.stage === 'done' ? ' ' + state.version : state.stage === 'failed' ? (lang === 'zh' ? '：' : ': ') + installReason(state.reason) : '…') : '';
  }

  function installReason(reason) {
    if (lang !== 'zh') {
      if (/版本格式/.test(reason || '')) return 'Use vX.Y.Z or vX.Y.Z-beta.N (N must be a positive integer without leading zeros).';
      return reason || 'Installation failed; check wanctl logs on the device.';
    }
    var missing = /^version (.+) was not found in the official releases$/.exec(reason || '');
    if (missing) return '找不到 ' + missing[1] + ' 这个版本';
    var unreachable = /^the device could not reach (.+)$/.exec(reason || '');
    if (unreachable) return '设备连不上 ' + unreachable[1];
    var translations = [
      [/an update was just installed; the agent is restarting/, '更新已安装，agent 正在重启。'],
      [/^wanctl installation failed; check the device logs$/, 'wanctl 安装失败，请查看设备日志。'],
      [/too old to be upgraded/, '这台设备的 wanctl 太旧，不能从网页升级。请在设备上运行 wanctl update；开着自动更新的话，它也会自己更新。'],
      [/did not finish within 10 minutes/, '安装未在 10 分钟内完成，请在设备上运行 wanctl logs 查看日志。'],
      [/an install is already running/, '已有安装正在进行。'],
      [/device is offline/, '设备已离线，请上线后重试。'],
      [/strictly newer/, '目标版本必须比当前版本新；不能安装相同版本或降级。'],
      [/development builds/, '开发版不能从网页升级。'],
      [/inside the Android app/, '这是 Android 应用内置副本，请使用应用内的更新检查。'],
      [/Android installation cannot restart/, '此 Android 安装无法在更新后自动重启，请在设备上运行 wanctl update。'],
      [/busy/, '设备正忙于会话、任务、桌面操作或审批，请完成后重试。'],
      [/no signed-in user/, '控制台没有已登录的用户，请先在设备上登录。'],
      [/cannot restart after/, '无法确认此进程能在更新后重启；请在设备上运行 wanctl update，再重启服务或任务。'],
      [/OpenCU installation requires Windows/, 'OpenCU 只能在 Windows 上安装。'],
      [/normal non-elevated token/, 'OpenCU 安装需要控制台用户的普通权限，请不要以管理员身份运行该用户的 agent。'],
      [/console user's session/, 'OpenCU 安装需要在已登录控制台用户的会话中运行。'],
      [/timed out/, '安装超时，请在设备上运行 wanctl logs 查看日志。'],
      [/OpenCU is in use/, 'OpenCU 正在使用中，请关闭使用它的会话后重试。'],
      [/another.*install|installation.*running/i, '另一个 OpenCU 安装正在进行，请等待完成后重试。'],
      [/no installed version/, '安装器已结束，但未读到 OpenCU 版本，请查看设备日志。'],
      [/LOCALAPPDATA/, '无法获取控制台用户的 LOCALAPPDATA 目录。'],
      [/cannot contain|cannot bound/, '无法限制安装器进程的运行时间，请在设备上手动安装 OpenCU。'],
      [/installer download/, '官方 OpenCU 安装脚本下载失败，请检查设备网络后重试。'],
      [/version must|choose wanctl|版本格式/, '版本格式应为 vX.Y.Z 或 vX.Y.Z-beta.N。']
    ];
    var path = /^binary directory (.+) is not writable/.exec(reason || '');
    if (path) return '二进制目录 ' + path[1] + ' 不可写；请在设备上以足够权限运行 wanctl update。';
    for (var i = 0; i < translations.length; i++) if (translations[i][0].test(reason || '')) return translations[i][1];
    return reason || '安装失败，请在设备上运行 wanctl logs 查看日志。';
  }
  function submitInstall(name, pkg, version) {
    installStates[name] = {package:pkg, version:version, stage:'downloading'};
    if (cur === name) paintDeviceVersions(devRow(name) || {});
    jpost('/api/devices/install?device=' + encodeURIComponent(name), {package:pkg, version:version}).then(function (state) {
      installStates[name] = state;
      if (cur === name) paintDeviceVersions(devRow(name) || {});
    }).catch(function (e) {
      installStates[name] = {package:pkg, version:version, stage:'failed', reason:e.message};
      if (cur === name) paintDeviceVersions(devRow(name) || {});
    });
  }
  $('#dUpgrade').onclick = function () {
    var name = cur, d = devRow(name) || {};
    var label = lang === 'zh' ? '升级 wanctl' : 'Upgrade wanctl';
    var promise = formBox(label, lang === 'zh' ? '升级' : 'Upgrade', [{key:'version', label:lang === 'zh' ? '版本（必须比当前版本新）' : 'Version (must be newer than installed)', hint:'v0.27.0-beta.1'}]);
    $('#formF input').value = d.wanctl_status === 'behind' ? latestWanctlVersion : '';
    $('#formF input').maxLength = 128;
    promise.then(function (v) { if (v) submitInstall(name, 'wanctl', v.version); });
  };
  $('#dOpenCUInstall').onclick = function () { submitInstall(cur, 'opencu', 'latest'); };
  setInterval(function () {
    var name = cur, d = devRow(name);
    if (!name || !d || d.shared || (d.owner && (!me || d.owner !== me.namespace)) || installPolling) return;
    installPolling = true;
    jget('/api/devices/install?device=' + encodeURIComponent(name)).then(function (state) {
      var previous = installStates[name] || {};
      installStates[name] = state;
      if (cur === name) paintDeviceVersions(devRow(name) || {});
      if (state.stage === 'done' && previous.stage !== 'done') loadDevices();
    }).catch(function () {}).then(function () { installPolling = false; });
  }, 2000);

  // 这一屏上「你是谁」决定的每一处，都在这里，一次算完。
  // 它要能跑两遍：设备页可能在设备清单到达之前就画完了（见 loadDevices），
  // 而这些结论一条都不能停在「清单还没到」那一刻的样子 —— 那一刻 devMeta 是
  // 空的，于是共享设备看起来像自己的：齿轮在、模式能点、横幅没有、指纹空着。
  function applyDeviceGating(name) {
    var m = devMeta[name] || {};
    var admin = mayAdminister(name);
    // 横幅在每一台共享设备上都出现，但说的不是同一件事：能管的那台要先说清
    // 你在管**谁**的机器，因为接下来这一屏和自己的设备长得一模一样。
    $('#dShared').hidden = !m.shared;
    if (m.shared) {
      $('#dShared').textContent = (admin ? t().manageBanner : t().roBanner)(m.owner || '—');
    }
    // 齿轮后面那一屏整页都是设备主人的东西（别名、通知、ADB、解绑），
    // manage 一条也够不着，所以共享设备上它照旧不出现 —— 少一屏点不动的开关。
    $('#dGear').hidden = !!m.shared;
    $('#dMode').disabled = !admin;
    // 待审批和信任与规则是「改这台机器」，跟着 manage 走。活动是「这台机器
    // 做过什么」，那是使用权的一部分：CLI 上的 wanctl logs 每个被授权方本来
    // 就有，同一份日志在门户里反而看不到，就又变成两套说法（ADR 0007）。
    // 点不动的两页直接不摆出来，而不是摆出来再说一句「你不能」。
    $$('.tab[data-tab="asks"],.tab[data-tab="trust"]').forEach(function (b) { b.hidden = !admin; });
    var d = devRow(name);
    $('#dFp').textContent = d ? (d.fingerprint || '') : '';
    paintDeviceVersions(d || {});
    return admin;
  }

  // 控制台只开一次。清单迟到时 applyDeviceGating 会重跑，那一遍不该把已经
  // 在轮询的连接再开一条。
  var consoleFor = null;
  function startConsole(name) {
    if (consoleFor === name) return;
    consoleFor = name;
    $('#dAsks').innerHTML = '';
    $('#dBlank').hidden = false;
    $('#dBlank').textContent = t().loading;
    renderConsole();
    // 设置只在自己的设备上加载：那一屏归设备主人，而且拉它会去要通知
    // 这类属主端点，后端对共享设备一律 403。
    if (!(devMeta[name] || {}).shared) loadDeviceSettings(name);
    poll(name);
  }
  function showReadOnlyConsole() {
    $('#dAsks').innerHTML = '';
    $('#dBlank').hidden = false;
    $('#dBlank').textContent = t().roConsole;
  }

  function openDevice(name) {
    cur = name;
    lastState = null;
    consoleFor = null;
    paintDeviceName(name);
    var admin = applyDeviceGating(name);
    showView('device');
    // 只有使用权时第一眼就是活动 —— 那是这一屏上唯一有内容的一页。
    selTab(admin ? 'asks' : 'log');
    var h = '#device/' + encodeURIComponent(name);
    // 设置页是这台设备的子路由。以前这里无条件改写地址，于是直接打开
    // #device/X/settings 会被换成 #device/X —— 页面对了，地址错了，
    // 刷新或后退就掉回设备页，收藏和分享出去的链接也不再指向同一屏。
    if (location.hash !== h && location.hash !== h + '/settings') history.pushState(null, '', h);
    if (!admin) { showReadOnlyConsole(); return; }
    startConsole(name);
  }
  function closeDevice() { pollGen++; cur = null; consoleFor = null; }

  /* 长轮询快照，而不是依赖异步推送 —— 推送穿不过中继那一跳的 HTTP 长轮询。
     换设备或离开时用世代号停掉旧循环。 */
  function poll(name) {
    var gen = ++pollGen;
    (function loop() {
      if (cur !== name || gen !== pollGen) return;
      setTimeout(function () {
        if (cur !== name || gen !== pollGen) return;
        jget('/api/devices/console?device=' + encodeURIComponent(name)).then(function (st) {
          if (cur !== name || gen !== pollGen) return;
          applyState(st);
          loop();
        }).catch(function (e) {
          if (cur !== name || gen !== pollGen) return;
          // 身份变了是终局，交给人决定：显示卡片并停掉轮询，
          // 而不是每 3 秒在一个过期视图后面重复失败。
          if (e.data && e.data.error === 'device_identity_changed') return renderIdentityChanged(e.data);
          loop();
        });
      }, 3000);
    })();
  }

  function renderConsole() {
    if (!cur) return Promise.resolve();
    return jget('/api/devices/console?device=' + encodeURIComponent(cur))
      .then(applyState)
      .catch(function (e) {
        if (e.data && e.data.error === 'device_identity_changed') return renderIdentityChanged(e.data);
        $('#dAsks').innerHTML = '';
        $('#dBlank').hidden = false;
        $('#dBlank').textContent = t().cantReach;
      });
  }

  var lastState = null;
  function applyState(st) {
    if (!st || !st.mode) return;
    lastState = st;
    paintDeviceVersions(devRow(cur) || {});
    $('#dsAdb').hidden = !(st.info && st.info.adb_pair) || !!(devMeta[cur] || {}).shared;   // 属主专属，与 manage 无关
    paintAdb(st.adb);
    // 审批手机只能是自己的安卓设备：只有 app 托管的 agent 收得了推送（ADR 0015）
    $('#dsPhone').hidden = !(st.info && st.info.platform === 'android') || !!(devMeta[cur] || {}).shared;
    curMode = st.mode;
    setModeUI(st.mode);

    var pend = st.pending || [], pairs = st.pending_pairings || [];
    var total = pend.length + pairs.length;
    $('#nWait').hidden = !total;
    $('#nWait').textContent = total;
    var ro = !mayAdminister(cur);
    $('#dAsks').innerHTML =
      pairs.map(function (p) { return pairCard(p, cur, ro, true); }).join('') +
      pend.map(function (p) { return askCard(p, cur, ro, true); }).join('');
    bindAsks($('#dAsks'));
    $('#dBlank').hidden = total > 0;
    $('#dBlank').textContent = t().noneOnDevice;

    var rules = st.rules || [];
    $('#rules').innerHTML = rules.length ? rules.map(function (r, i) {
      return '<tr><td>' + esc(r.kind) + '</td><td class="mono">' + esc(r.pattern) + '</td>' +
        '<td>' + (r.scope === 'dir' ? esc(r.dir || 'dir') : 'global') + '</td>' +
        '<td><button class="act danger" data-i="' + i + '">' + esc(t().del) + '</button></td></tr>';
    }).join('') : '<tr><td colspan="4" class="tempty">' + esc(t().noRules) + '</td></tr>';
    relabel();
    $$('#rules .act').forEach(function (b) {
      b.onclick = function () {
        if (adminGuard(cur)) return;
        jpost('/api/devices/rules', { device: cur, op: 'rm', index: +b.dataset.i })
          .then(renderConsole).catch(oops);
      };
    });

    var tr = st.trusted || [];
    $('#trusted').innerHTML = tr.length ? tr.map(function (x) {
      var isPortal = x.name === 'portal';
      return '<tr><td><b>' + esc(x.label || x.name || '—') + '</b>' +
        (x.name && x.label ? '<span class="sub">' + esc(x.name) + '</span>' : '') + '</td>' +
        // 整串。这张表的职责就是核对控制端的身份，而 30 个字符的 base64
        // 前缀既核对不了、又看不出被切过（以前连省略号都没有）。
        // 它在手机上竖排、在宽屏上自己折行，都不会顶破布局。
        '<td class="mono">' + esc(x.fp || '') + '</td>' +
        '<td>' + (x.last_seen ? esc(ago(x.last_seen)) : '—') + '</td>' +
        '<td>' + (isPortal ? '<span class="dim">' + esc(t().webConsole) + '</span>'
          : '<button class="act danger" data-fp="' + esc(x.fp) + '">' + esc(t().revoke) + '</button>') + '</td></tr>';
    }).join('') : '<tr><td colspan="4" class="tempty">' + esc(t().noTrusted) + '</td></tr>';
    relabel();
    $$('#trusted .act').forEach(function (b) {
      b.onclick = function () {
        if (adminGuard(cur)) return;
        confirmBox(t().revokeTrustT, t().revokeTrustM, t().revoke).then(function (ok) {
          if (!ok) return;
          jpost('/api/devices/untrust', { device: cur, fp: b.dataset.fp })
            .then(function () { toast(t().revoke); return renderConsole(); }).catch(oops);
        });
      };
    });
  }

  function renderIdentityChanged(d) {
    var ro = !mayAdminister(cur);
    $('#dBlank').hidden = true;
    $('#dAsks').innerHTML = '<div class="ask">' +
      '<div class="head"><span class="host no">' + esc(t().idChanged) + '</span></div>' +
      '<div class="body"><p style="margin:0 0 16px">' + esc(t().idBody) + '</p><dl class="kv">' +
        '<dt>' + esc(t().idPinned) + '</dt><dd>' + esc(d.pinned || '') + '</dd>' +
        '<dt>' + esc(t().idOffered) + '</dt><dd class="no">' + esc(d.offered || '') + '</dd>' +
      '</dl></div>' +
      '<div class="acts">' + (ro ? '<span class="dim">' + esc(t().roConsole) + '</span>'
        : '<button class="btn" id="idOK">' + esc(t().idAccept) + '</button>') + '</div></div>';
    var b = $('#idOK');
    if (b) b.onclick = function () {
      confirmBox(t().idAcceptT, t().idAcceptM, t().confirm).then(function (ok) {
        if (!ok) return;
        jpost('/api/devices/identity/accept', { device: cur, fingerprint: d.offered }).then(function () {
          toast(t().saved);
          var n = cur; renderConsole(); poll(n);
        }).catch(oops);
      });
    };
  }

  function selTab(name) {
    $$('.tab').forEach(function (x) { x.classList.toggle('on', x.dataset.tab === name); });
    $$('.pane').forEach(function (p) { p.classList.toggle('show', p.dataset.pane === name); });
    if (name === 'log') loadLog();
  }
  $$('.tab').forEach(function (x) { x.onclick = function () { selTab(x.dataset.tab); }; });
  $('#back').onclick = function () { go('devices'); };

  /* ── 执行模式菜单 ──────────────────────────────────────────────────
     以前这里是一个原生 <select> 的 onchange。换掉的理由是弹层的形状：
     macOS Chrome 把下拉弹成一张系统菜单，它盖住胶囊、还往左上方飘，
     于是「全放行」这个后果最重的开关看起来不长在这一行上。

     下面这几个函数跟那个 onchange 逐条对齐：只读设备先拦下、切到 bypass
     先问一句、POST 失败退回原值。多出来的只有一条 —— 点已经选中的那条
     直接关掉菜单，因为 select 的 change 本来就只在真的变了时才发。 */
  var modeWrap = $('#dModeWrap'), modeBtn = $('#dMode'), modeList = $('#dModeList');
  var modeOpts = $$('.modeopt', modeList);
  var modeOpen = false, modeIx = 0;

  // 胶囊上的字是从选中那条上抄过来的，连同它的 data-en/data-zh ——
  // 切语言时 applyLang 那一遍扫描会把胶囊一起改掉，这里不另开一份字典。
  function setModeUI(mode) {
    var opt = modeOpts.filter(function (o) { return o.dataset.v === mode; })[0] || modeOpts[0];
    var src = $('span', opt), lbl = $('#dModeLbl');
    lbl.setAttribute('data-en', src.getAttribute('data-en'));
    lbl.setAttribute('data-zh', src.getAttribute('data-zh'));
    lbl.textContent = src.textContent;
    modeBtn.className = 'modesel' + (mode === 'bypass' ? ' bypass' : '');
    modeOpts.forEach(function (o) { o.setAttribute('aria-selected', o === opt ? 'true' : 'false'); });
  }

  function modeMenu(show) {
    modeOpen = show;
    modeList.hidden = !show;
    modeBtn.setAttribute('aria-expanded', show ? 'true' : 'false');
    modeList.style.left = '0';
    if (!show) {
      modeOpts.forEach(function (o) { o.classList.remove('on'); });
      return;
    }
    // 左对齐胶囊是常态；只有胶囊靠得太右、菜单会顶出屏幕时才往回收。
    // 横向溢出在手机上不只是被切掉一块：Chrome 会把布局视口跟着撑宽，
    // 然后所有 position:fixed 的浮层按那个被撑坏的宽度居中（见 app.css 的手机断点）。
    var r = modeList.getBoundingClientRect(), over = r.right - (window.innerWidth - 8);
    if (over > 0) modeList.style.left = -Math.min(over, Math.max(0, r.left - 8)) + 'px';
  }

  function modeFocus(i) {
    modeIx = (i + modeOpts.length) % modeOpts.length;
    modeOpts.forEach(function (o, k) { o.classList.toggle('on', k === modeIx); });
    modeOpts[modeIx].focus();
  }

  function pickMode(next) {
    modeMenu(false);
    modeBtn.focus();
    if (next === curMode) return;
    if (adminGuard(cur)) return;
    var apply = function () {
      jpost('/api/devices/mode', { device: cur, mode: next }).then(renderConsole).catch(function (e) {
        setModeUI(curMode); oops(e);
      });
    };
    setModeUI(next);
    if (next === 'bypass') {
      confirmBox(t().bypassT, t().bypassM, t().confirm).then(function (ok) {
        if (ok) apply(); else setModeUI(curMode);
      });
      return;
    }
    apply();
  }

  modeBtn.onclick = function () {
    if (modeOpen) return modeMenu(false);
    modeMenu(true);
    modeFocus(Math.max(0, modeOpts.map(function (o) {
      return o.getAttribute('aria-selected');
    }).indexOf('true')));
  };
  // Enter / 空格由 button 自己变成 click；方向键补上「不看就能开」的那一半。
  modeBtn.onkeydown = function (e) {
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
    e.preventDefault();
    if (!modeOpen) modeBtn.click();
  };
  modeList.onkeydown = function (e) {
    if (e.key === 'ArrowDown') { e.preventDefault(); modeFocus(modeIx + 1); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); modeFocus(modeIx - 1); }
    else if (e.key === 'Home') { e.preventDefault(); modeFocus(0); }
    else if (e.key === 'End') { e.preventDefault(); modeFocus(modeOpts.length - 1); }
    else if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); pickMode(modeOpts[modeIx].dataset.v); }
    else if (e.key === 'Escape') { e.preventDefault(); modeMenu(false); modeBtn.focus(); }
    else if (e.key === 'Tab') modeMenu(false);
  };
  modeOpts.forEach(function (o) {
    o.onclick = function () { pickMode(o.dataset.v); };
  });
  // 点外面关。挂在 click 而不是 mousedown 上：mousedown 会在胶囊自己的 click
  // 之前把菜单关掉，那一下点击于是变成「关了又开」，看着像没反应。
  document.addEventListener('click', function (e) {
    if (modeOpen && !modeWrap.contains(e.target)) modeMenu(false);
  });

  $('#rAdd').onclick = function () {
    if (adminGuard(cur)) return;
    formBox(t().addRule, t().addRule, [
      { key: 'kind', label: t().ruleKind, options: ['exec', 'read', 'write'] },
      { key: 'pattern', label: t().rulePattern, hint: t().rulePlaceholder }
    ]).then(function (v) {
      if (!v || !v.pattern) return;
      jpost('/api/devices/rules', {
        device: cur, op: 'add', kind: v.kind, pattern: v.pattern,
        scope: v.kind !== 'exec' ? 'dir' : 'global'
      }).then(renderConsole).catch(oops);
    });
  };

  // 中文界面把裁决原值换成中文；英文界面照旧显示原值。
  // 「denied: 原因」这种带原因的，只翻前缀，原因是设备写的，原样留着。
  function verdictText(dec) {
    var zh = t().verdicts;
    if (!dec || !zh) return dec || '—';
    if (zh[dec]) return zh[dec];
    var m = /^denied: (.+)$/.exec(dec);
    return m ? zh.denied + '：' + m[1] : dec;
  }
  // 合并过的连接（同一来源连续 n 次）显示成一段时间：同一天只写一次日期。
  function logWhen(e) {
    if (!e.count || !e.first_ts) return fmt(e.ts);
    var a = fmt(e.first_ts), b = fmt(e.ts);
    return a.slice(0, 10) === b.slice(0, 10) ? a + '–' + b.slice(11) : a + ' – ' + b;
  }

  // 最近一次取到的活动日志：切换语言时用它重画，不再去设备取一次。
  var shownLog = null;
  function paintLog(xs) {
    shownLog = xs;
    $('#devlog').innerHTML = xs.length ? xs.map(function (e) {
      var dec = e.decision || '';
      // 退出码由设备控制，必须转义（审计 2026-08-28, SEC-C-01）
      var exit = (e.exit === 0 || e.exit) ? esc('' + e.exit) : '—';
      return '<tr><td>' + esc(logWhen(e)) + '</td>' +
        '<td class="mono">' + esc((e.detail || (e.type === 'connect' && dec === 'accepted' ? t().connected : '—')) +
          (e.count > 1 ? t().times(e.count) : '')) +
          (e.cwd ? '<span class="sub">' + esc(e.cwd) + '</span>' : '') + '</td>' +
        '<td>' + esc(cut(e.peer_name || e.peer_fp || '—', 20)) + '</td>' +
        '<td' + (/den/i.test(dec) ? ' class="no"' : '') + '>' + esc(verdictText(dec)) + '</td>' +
        '<td class="num">' + exit + '</td></tr>';
    }).join('') : '<tr><td colspan="5" class="tempty">' + esc(t().noLog) + '</td></tr>';
    relabel();
  }

  function loadLog() {
    if (!cur) return;
    shownLog = null;
    $('#devlog').innerHTML = '<tr><td colspan="5" class="tempty">' + esc(t().loading) + '</td></tr>';
    jget('/api/devices/logs?device=' + encodeURIComponent(cur)).then(function (d) {
      paintLog((d.logs || []).slice().reverse());
    }).catch(function (e) {
      $('#devlog').innerHTML = '<tr><td colspan="5" class="tempty">' + esc(t().cantReach) + '</td></tr>';
      oops(e);
    });
  }
  $('#logReload').onclick = loadLog;

  /* ── 设备设置（齿轮在哪一层就是哪一层的设置） ─────────────────────── */
  var devNotify = {};

  function health(el, h, empty) {
    if (!h) { el.className = 'note'; el.textContent = empty || t().noAttempts; return; }
    var when = fmt(h.attempted_at);
    if (h.result === 'failure') {
      el.className = 'note warn';
      el.textContent = t().lastFail(when, h.error || ('HTTP ' + (h.http_status || '—')));
      return;
    }
    el.className = 'note';
    el.textContent = t().lastOK(when);
  }

  function loadDeviceSettings(name) {
    $('#dsName').textContent = devName(name).label;
    $('#dsAdb').hidden = true;
    $('#dsAdbForm').reset();
    $('#dsAdbResult').textContent = '';
    $('#dsAliasIn').value = aliasOf(name);
    $('#dsAliasIn').placeholder = t().aliasNone;

    jget('/api/devices/notify?device=' + encodeURIComponent(name)).then(function (c) {
      if (cur !== name) return;
      devNotify = c; $('#dsNotify').hidden = false; paintDevNotify();
    }).catch(function () { $('#dsNotify').hidden = true; });
    loadPhone(name);
  }

  /* 审批手机：每个命名空间一台，开关在那台安卓设备的设置里 */
  var phone = {}, phoneBusy = false;
  function loadPhone(name) {
    jget('/api/approval-phone').then(function (c) {
      if (cur !== name) return;
      phone = c; paintPhone();
    }).catch(function () { $('#dsPhone').hidden = true; });
  }
  function paintPhone(extra) {
    var mine = !!phone.device && phone.device === cur;
    $('#dsPhoneSw').className = 'sw' + (mine ? ' on' : '');
    $('#dsPhoneTxt').textContent = mine ? t().phoneOn : t().phoneOff;
    var note = $('#dsPhoneNote');
    note.className = 'note' + (mine && !phone.online && !extra ? ' warn' : '');
    note.textContent = extra || (mine ? (phone.online ? t().phoneOnline : t().phoneOffline)
      : (phone.device ? t().phoneElsewhere(devName(phone.device).label) : t().phoneHint));
  }
  $('#dsPhoneSw').onclick = function () {
    if (!cur || roGuard(cur) || phoneBusy) return;
    var name = cur, on = phone.device !== cur;
    phoneBusy = true;
    jpost('/api/approval-phone', { device: on ? name : '' }).then(function () {
      if (cur !== name) return;
      phone = { device: on ? name : '', online: on };
      paintPhone(on ? t().phoneSent : '');
    }).catch(function (e) {
      if (cur !== name) return;
      var k = errSay[errCode(e)];
      paintPhone(k ? t()[k] : t().failedGeneric);
      $('#dsPhoneNote').className = 'note warn';
    }).finally(function () { phoneBusy = false; });
  };
  /* ADB 常驻状态（v0.20.2）。agent 每分钟、端口一变、配对一完成就探一次 adb，
     随控制台快照带过来；手机 App 的提权通道那一行用的是同一个值。旧 agent
     不带 adb 字段，只摆配对表单，和以前一样。 */
  var adbFormFor = null;   // 点了「配对 / 重新配对」的那台设备；换设备就收起
  var adbKey = { connected: 'On', no_port: 'NoPort', unpaired: 'Unpaired', confirm: 'Confirm', off: 'Off' };
  function paintAdb(link) {
    var row = $('#dsAdbState'), box = $('#dsAdbPairBox'), rp = $('#dsAdbRepair');
    if (!link) { row.hidden = true; box.hidden = false; return; }
    var k = adbKey[link.state] || 'Err', fix = k === 'Unpaired' || k === 'Confirm' || k === 'Err';
    if (k === 'On' && adbFormFor === cur) { adbFormFor = null; $('#dsAdbResult').textContent = ''; }
    var open = adbFormFor === cur;
    row.hidden = false;
    row.className = 'row adb-state' + (k === 'On' ? ' on' : '');
    $('#dsAdbDot').hidden = k === 'On';
    $('#dsAdbDot').className = 'dot off';
    $('#dsAdbOk').toggleAttribute('hidden', k !== 'On');   // SVG 没有 .hidden 属性，只认这个 attribute
    $('#dsAdbHead').textContent = t()['adb' + k];
    $('#dsAdbSay').textContent = t()['adb' + k + 'Say'];
    // 原始报错是英文、给排查用的，折叠起来，不当成给主人看的那句话。
    $('#dsAdbWhy').hidden = k !== 'Err' || !link.reason;
    $('#dsAdbReason').textContent = link.reason || '';
    rp.hidden = k === 'On' || open;
    rp.textContent = fix ? t().adbRepair : t().adbPair;
    rp.className = fix ? 'btn' : 'btn soft';
    box.hidden = !open;
  }
  $('#dsAdbRepair').onclick = function () {
    if (!cur || roGuard(cur)) return;
    adbFormFor = cur;
    paintAdb(lastState && lastState.adb);
    $('#dsAdbPort').focus();
  };
  var adbPairBusy = false;
  $('#dsAdbForm').onsubmit = function (event) {
    event.preventDefault();
    if (!cur || roGuard(cur) || adbPairBusy) return;
    var name = cur, port = Number($('#dsAdbPort').value), code = $('#dsAdbCode').value;
    var result = $('#dsAdbResult'), button = $('#dsAdbSubmit');
    if (!Number.isInteger(port) || port < 1 || port > 65535 || !/^[0-9]{6}$/.test(code)) {
      result.textContent = lang === 'zh' ? '请填写有效端口和六位配对码。' : 'Enter a valid port and six-digit code.'; return;
    }
    adbPairBusy = true; button.disabled = true;
    result.textContent = lang === 'zh' ? '正在配对，请保持手机上的配对码弹窗打开…' : 'Pairing… Keep the pairing dialog open on the phone.';
    $('#dsAdbCode').value = '';
    jpost('/api/devices/adb-pair', { device:name, port:port, code:code }).then(function () {
      if (cur !== name) return;
      // 有状态行的 agent 几秒内就报回结果；旧 agent 只能靠这一句提醒。
      result.textContent = lastState && lastState.adb ? t().adbChecking : (lang === 'zh' ? '配对成功。请保持无线调试开启，并在手机 App 中启用提权通道。' : 'Paired. Keep Wireless debugging on and enable elevation in the phone app.');
    }).catch(function (error) {
      if (cur !== name) return;
      result.textContent = (lang === 'zh' ? '配对失败，请重新打开配对码弹窗后重试。' : 'Pairing failed. Open a new pairing-code dialog and retry.') + ' ' + error.message;
    }).finally(function () { adbPairBusy = false; button.disabled = false; });
  };

  function paintDevNotify() {
    var on = !!devNotify.enabled;
    $('#dsNotifySw').className = 'sw' + (on ? ' on' : '');
    $('#dsNotifyTxt').textContent = on ? t().notifyDevOn : t().notifyDevOff;
    health($('#dsNotifyHealth'), devNotify.health);
  }
  $('#dsNotifySw').onclick = function () {
    if (roGuard(cur)) return;
    jpost('/api/devices/notify', { device: cur, enabled: !devNotify.enabled })
      .then(function (r) { return r.json(); })
      .then(function (saved) { saved.health = devNotify.health; devNotify = saved; paintDevNotify(); })
      .catch(oops);
  };

  // 中继把这三种拒绝写成裸 token；照着翻成一句人话，其余错误照常走 oops。

  $('#dsAliasSave').onclick = function () {
    if (!cur || roGuard(cur)) return;
    var name = cur, v = $('#dsAliasIn').value.trim();
    jpost('/api/devices/alias', { device: name, alias: v })
      .then(function () { return loadDevices(); })
      .then(function () { toast(v ? t().saved : t().cleared); })
      .catch(oops);
  };

  $('#dsRemove').onclick = function () {
    if (!cur || roGuard(cur)) return;
    var name = cur;
    confirmBox(t().removeDevT, t().removeDevM(name), t().remove).then(function (ok) {
      if (!ok) return;
      jpost('/api/devices/remove', { device: name }).then(function () {
        // Commit the confirmed deletion locally before navigation. Ignore any
        // list response that started before it, then reconcile with the server.
        deviceListVersion++;
        noteDevices(devices.filter(function (device) { return device.name !== name; }));
        delete waitCount[name];
        renderDevices();
        toast(t().remove);
        if (cur === name) go('devices');
        return loadDevices();
      }).catch(oops);
    });
  };

  /* ── 设置 ────────────────────────────────────────────────────────────
     设置和设备设置都是页面，顶栏因此一直在 —— 覆盖层会把「你是谁」盖掉。
     更新日志仍是浮层：它是只读速览，不值得一个地址。 */
  $('#gear').onclick = function () { go('settings'); };
  $('#webfetchConnect').onclick = function () { location.href = '/webfetch/connect'; };
  $('#sClose').onclick = function () { go('devices'); };
  $('#sBack').onclick = function () { go('settings'); };
  $('#dGear').onclick = function () { go('device/' + encodeURIComponent(cur) + '/settings'); };
  $('#dsClose').onclick = function () { go('device/' + encodeURIComponent(cur)); };
  $('#clClose').onclick = function () { $('#clSheet').classList.remove('show'); };
  $('#ver').onclick = function () { $('#clSheet').classList.add('show'); loadChangelog(); };
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape') $('#clSheet').classList.remove('show');
  });

  var curSet = 'tokens';
  var setLoaders = {
    tokens: loadTokens, notify: loadNotify, telemetry: loadTelemetry, email: loadEmail,
    invites: function () { loadRequests(); return loadInvites(); },
    friends: loadFriends, acl: loadACL, downloads: loadDownloads, audit: loadAudit
  };
  // 角色在这里拦，不只在导航项的 hidden 上拦。服务端的 requireAdmin 一直是好的
  // （TestInvitesRejectNonAdmin 断言 403，relay 根本没被碰到），漏的是路由：
  // 直接敲 #settings/invites 就能把管理员视图打开。见 issue #10。
  function allowedSet(s) {
    if (!setLoaders[s]) return 'tokens';
    if (s === 'invites' && !(me && me.role === 'admin')) return 'tokens';
    if (s === 'email' && !(me && me.mail)) return 'tokens';
    return s;
  }
  // 设置有两级，空的那一级就是清单本身：`#settings` 是清单，
  // `#settings/tokens` 是其中一节。窄屏上一次只显示一级（app.css 的 760 断点），
  // 宽屏上两级永远同时在，所以那里两个地址渲染出来是同一张页面。
  function openSheet(s) {
    var list = !s;
    if (!list) curSet = allowedSet(s);
    var k = curSet;
    $$('.sgroup button[data-s]').forEach(function (b) { b.classList.toggle('on', b.dataset.s === k); });
    $$('.sview').forEach(function (v) { v.classList.toggle('show', v.dataset.s === k); });
    $('.settings').dataset.level = list ? 'list' : 'section';
    showView('settings');
    // 清单这一级也照样加载：宽屏上那一节就在旁边显示着，不加载它是空的。
    if (setLoaders[k]) setLoaders[k]();
  }
  $$('.sgroup button[data-s]').forEach(function (b) {
    b.onclick = function () { go('settings/' + b.dataset.s); };
  });
  // 文档不再由门户渲染，链到文档站（2026-09-04 上线，中英双语）。
  $('#docsLink').onclick = function () {
    window.open('https://wc.z10.dev/docs/', '_blank', 'noopener');
  };

  /* ── 令牌 ────────────────────────────────────────────────────────── */
  function loadTokens() {
    jget('/api/tokens').then(function (d) {
      var xs = d.tokens || [];
      $('#tokens').innerHTML = xs.length ? xs.map(function (x) {
        var rev = !!x.revoked_at;
        var expired = !!x.expires_at && new Date(x.expires_at).getTime() <= Date.now();
        var scope = (x.devices || []).map(function (device) {
          return typeof device === 'string' ? device : ((device.namespace ? device.namespace + '/' : '') + device.id);
        }).join(', ');
        var delegated = x.kind === 'delegated' || !!x.grant_id;
        var scopeLine = delegated ? t().delegated + (scope ? ' · ' + scope : '') : t().allDevices;
        if (x.kind === 'scoped') scopeLine = t().scoped + ' · ' + (x.scoped_command || '') + ' · ' + (x.scoped_device || '');
        return '<tr' + (rev || expired ? ' class="dim"' : '') + '><td>' + esc(x.label || '—') +
          '<span class="token-scope">' + esc(scopeLine) + '</span></td>' +
          '<td>' + esc(fmt(x.created_at)) + '</td>' +
          '<td>' + (x.expires_at ? esc(fmt(x.expires_at)) : esc(t().never2)) + '</td>' +
          '<td>' + esc(rev ? t().revoked : expired ? t().expired : t().active) + '</td>' +
          '<td>' + (rev || expired ? '' : '<button class="act danger" data-i="' + x.id + '">' + esc(t().revoke) + '</button>') + '</td></tr>';
      }).join('') : '<tr><td colspan="5" class="tempty">' + esc(t().noTokens) + '</td></tr>';
      relabel();
      $$('#tokens .act').forEach(function (b) {
        b.onclick = function () {
          jpost('/api/tokens/revoke', { id: Number(b.dataset.i) }).then(loadTokens).catch(oops);
        };
      });
    }).catch(oops);
  }
  $('#tAdd').onclick = function () {
    formBox($('#tAdd').textContent, t().issue, [
      { key: 'label', label: t().label, hint: t().labelPlaceholder },
      { key: 'days', label: t().expiry, type: 'number', min: 0 }
    ]).then(function (v) {
      if (!v) return;
      jpost('/api/tokens', { label: v.label || '', days: parseInt(v.days || '0', 10) || 0 })
        .then(function (r) { return r.json(); })
        .then(function (j) { $('#tVal').textContent = j.token; $('#tSlip').classList.add('show'); loadTokens(); })
        .catch(oops);
    });
  };
  function copier(btn, src) {
    btn.onclick = function () {
      if (navigator.clipboard) navigator.clipboard.writeText($(src).textContent);
      var old = btn.textContent;
      btn.textContent = t().copied;
      setTimeout(function () { btn.textContent = old; }, 1400);
    };
  }
  copier($('#tCopy'), '#tVal');

  /* ── 邮箱 ──────────────────────────────────────────────────────────
     地址归中继管，这里只读、发确认信、撤回没确认的修改；确认在信里那个
     链接上完成。卡片的样子只由 data-mode 决定：view / edit / pending。

     有一封确认信在路上时，这一节隔几秒自己再问一次：人多半在手机上点链接，
     桌面上开着的这一页不该还要人回来刷新才看到新地址。 */
  var emailTimer = null, emailPending = '';
  function emailMode(m) { $('#eCard').dataset.mode = m; }
  function loadEmail() {
    clearTimeout(emailTimer);
    jget('/auth/email/status').then(function (c) {
      $('#eCur').textContent = c.confirmed || t().emailNone;
      emailPending = c.pending || '';
      $('#ePendAddr').textContent = emailPending;
      // 正在改的时候不打断：轮询只更新文字，不把展开的输入框收起来。
      if ($('#eCard').dataset.mode !== 'edit') emailMode(emailPending ? 'pending' : 'view');
      if (emailPending) {
        emailTimer = setTimeout(function () {
          if (curSet === 'email' && $('[data-view="settings"]').classList.contains('show')) loadEmail();
        }, 5000);
      }
    }).catch(oops);
  }
  function sendEmail(address, btn) {
    btn.disabled = true;
    return jpost('/auth/email/send', { address: address, next: '/#settings/email' }).then(function (r) {
      return r.json();
    }).then(function (b) {
      toast(t().emailSent(b.address || address));
      $('#eIn').value = '';
      emailMode('pending');
      loadEmail();
    }).catch(oops).then(function () { btn.disabled = false; });
  }
  $('#eEdit').onclick = function () {
    emailMode('edit');
    $('#eIn').focus();
  };
  $('#eCancel').onclick = function () {
    $('#eIn').value = '';
    emailMode(emailPending ? 'pending' : 'view');
  };
  $('#eSend').onclick = function () {
    var address = $('#eIn').value.trim();
    if (!address) { $('#eIn').focus(); return; }
    sendEmail(address, $('#eSend'));
  };
  $('#eIn').onkeydown = function (e) { if (e.key === 'Enter') $('#eSend').click(); };
  $('#eResend').onclick = function () { if (emailPending) sendEmail(emailPending, $('#eResend')); };
  $('#eDrop').onclick = function () {
    $('#eDrop').disabled = true;
    jpost('/auth/email/cancel', {}).then(function () {
      toast(t().emailDropped);
      loadEmail();
    }).catch(oops).then(function () { $('#eDrop').disabled = false; });
  };

  /* ── 通知 ────────────────────────────────────────────────────────── */
  var notify = {};
  function loadNotify() {
    jget('/api/notify').then(function (c) {
      notify = c;
      $('#nTxt').textContent = c.configured ? t().notifyOn(c.format) : t().notifyOff;
      $('#nURL').value = ''; $('#nURL').placeholder = c.url || 'https://...';
      $('#nFormat').value = c.format || 'feishu';
      $('#nKeyword').value = c.keyword || '';
      $('#nSecret').value = '';
      $('#nSecret').placeholder = c.secret_set ? '••••••••' : '';
      [['#nApproval', 'on_approval'], ['#nExec', 'on_exec'], ['#nLifecycle', 'on_lifecycle'],
       ['#nSecurity', 'on_security'], ['#nFailures', 'exec_failures_only'], ['#nDetail', 'include_detail']
      ].forEach(function (p) { $(p[0]).checked = !!c[p[1]]; });
      $('#nClear').checked = false;
      health($('#nHealth'), c.health);
    }).catch(oops);
  }
  $('#nSave').onclick = function () {
    var body = {
      format: $('#nFormat').value, keyword: $('#nKeyword').value.trim(),
      on_approval: $('#nApproval').checked, on_exec: $('#nExec').checked,
      on_lifecycle: $('#nLifecycle').checked, on_security: $('#nSecurity').checked,
      exec_failures_only: $('#nFailures').checked, include_detail: $('#nDetail').checked
    };
    var url = $('#nURL').value.trim(), secret = $('#nSecret').value.trim();
    if (url) body.url = url;
    if (secret || $('#nClear').checked) body.secret = secret;
    jpost('/api/notify', body).then(function () { toast(t().saved); loadNotify(); }).catch(oops);
  };
  $('#nTest').onclick = function () {
    var b = $('#nTest'); b.disabled = true;
    jpost('/api/notify/test', {}).then(function (r) { return r.json(); }).then(function (d) {
      if (d.error) { $('#nHealth').className = 'note warn'; $('#nHealth').textContent = d.error; }
      else toast(t().sent);
    }).catch(oops).then(function () { b.disabled = false; });
  };
  $('#nDelete').onclick = function () {
    confirmBox(t().clearNotifyT, t().clearNotifyM, t().del).then(function (ok) {
      if (!ok) return;
      jpost('/api/notify', { delete: true }).then(function () { toast(t().cleared); loadNotify(); }).catch(oops);
    });
  };

  /* ── 遥测与诊断 ──────────────────────────────────────────────────── */
  var telPref = { enabled: false, updated_at: null }, telBusy = false, telSummaryData = null;
  function humanBytes(n) {
    n = Number(n) || 0;
    if (n <= 0) return '0 B';
    if (n < 1024) return n + ' B';
    if (n < 1048576) return (n / 1024).toFixed(1) + ' KB';
    if (n < 1073741824) return (n / 1048576).toFixed(1) + ' MB';
    return (n / 1073741824).toFixed(2) + ' GB';
  }
  function paintTelemetryPref() {
    var on = !!(telPref && telPref.enabled);
    var sw = $('#telSw');
    sw.className = 'sw' + (on ? ' on' : '');
    sw.setAttribute('aria-checked', on ? 'true' : 'false');
    $('#telTxt').textContent = on ? t().telOn : t().telOff;
    $('#telStateHint').textContent = on ? t().telOnHint : t().telOffHint;
    var upd = $('#telUpdated');
    if (telPref && telPref.updated_at) {
      upd.hidden = false;
      upd.textContent = t().telUpdated(fmt(telPref.updated_at));
    } else {
      upd.hidden = true;
      upd.textContent = '';
    }
  }
  function paintTelemetrySummary(s) {
    if (!s) {
      $('#telSessions').textContent = '—';
      $('#telTransfer').textContent = '—';
      $('#telLatency').textContent = '—';
      $('#telHedge').textContent = '—';
      $('#telLAN').textContent = '—';
      return;
    }
    var note = $('#telSumNote');
    note.className = 'tcap';
    note.textContent = s.total_events > 0 ? t().telEvents(s.total_events) : t().telEmpty;
    $('#telSessions').textContent = s.session_count > 0
      ? t().telSessFmt(s.session_count, s.session_ok || 0, s.session_err || 0)
      : '0';
    var pct = Number(s.compression_savings_pct || 0).toFixed(1);
    var mbps = s.throughput_mbps > 0 ? Number(s.throughput_mbps).toFixed(2) : '';
    $('#telTransfer').textContent = (s.transfer_count > 0 || s.bytes_raw > 0)
      ? t().telTxFmt(humanBytes(s.bytes_raw), humanBytes(s.bytes_wire), pct, mbps)
      : '0 B';
    var lat = [];
    if (s.dial_ms && s.dial_ms.count > 0) lat.push(t().telDial + ' ' + s.dial_ms.p50_ms + ' / ' + s.dial_ms.p95_ms + ' ms');
    if (s.first_byte_ms && s.first_byte_ms.count > 0) lat.push(t().telFirstByte + ' ' + s.first_byte_ms.p50_ms + ' / ' + s.first_byte_ms.p95_ms + ' ms');
    if ((s.p50_chunk_ms && s.p50_chunk_ms.count > 0) || (s.p95_chunk_ms && s.p95_chunk_ms.count > 0)) {
      var cp50 = s.p50_chunk_ms ? s.p50_chunk_ms.p50_ms : 0;
      var cp95 = s.p95_chunk_ms ? s.p95_chunk_ms.p95_ms : 0;
      lat.push(t().telChunk + ' ' + cp50 + ' / ' + cp95 + ' ms');
    }
    $('#telLatency').textContent = lat.length ? lat.join(' · ') : '—';
    $('#telHedge').textContent = s.hedge_sent > 0
      ? (s.hedge_won || 0) + ' / ' + s.hedge_sent + ' (' + Number(s.hedge_win_rate_pct || 0).toFixed(1) + '%)'
      : '0 / 0 (—)';
    $('#telLAN').textContent = s.lan_attempted > 0
      ? (s.lan_ok || 0) + ' / ' + s.lan_attempted + ' (' + Number(s.lan_success_rate_pct || 0).toFixed(1) + '%)'
      : '0 / 0 (—)';
  }
  function loadTelemetrySummary(showErrToast) {
    $('#telSumNote').className = 'tcap';
    $('#telSumNote').textContent = t().loading;
    return jget('/api/telemetry/summary?since=24h').then(function (s) {
      telSummaryData = s;
      paintTelemetrySummary(s);
    }).catch(function (e) {
      telSummaryData = null;
      paintTelemetrySummary(null);
      $('#telSumNote').className = 'tcap no';
      $('#telSumNote').textContent = t().telErr;
      if (showErrToast) oops(e);
    });
  }
  function loadTelemetry() {
    paintTelemetryPref();
    jget('/api/telemetry/pref').then(function (p) {
      telPref = p || { enabled: false };
      paintTelemetryPref();
    }).catch(oops);
    loadTelemetrySummary(false);
  }
  $('#telSw').onclick = function () {
    if (telBusy) return;
    var next = !(telPref && telPref.enabled);
    telBusy = true;
    $('#telSw').disabled = true;
    jpost('/api/telemetry/pref', { enabled: next }).then(function (r) {
      return r.text().then(function (txt) {
        return txt ? JSON.parse(txt) : { enabled: next };
      });
    }).then(function (saved) {
      telPref = saved || { enabled: next };
      paintTelemetryPref();
      toast(telPref.enabled ? t().telSavedOn : t().telSavedOff);
    }).catch(oops).finally(function () {
      telBusy = false;
      $('#telSw').disabled = false;
    });
  };
  $('#telRefresh').onclick = function () { loadTelemetrySummary(true); };

  /* ── 申请访问 ─────────────────────────────────────────────────────────
     陌生人从官网点进来、用 GitHub 登录、在等待邀请页上申请，就落在这里。
     它跟主屏那块聚合待审批是同一个组件：有人在等你决定。
     「通过」不是第二套准入机制 —— 它写的就是一条绑定登录名的普通邀请，
     跟「新建邀请」写的是同一张表。 */
  function reqCard(r) {
    var note = (r.note || '').trim();
    return '<div class="ask" data-rid="' + esc(r.id) + '">' +
      '<div class="head">' +
        '<span class="host">' + esc(r.login) + '</span>' +
        '<span class="what">' + esc(t().reqWants) + '</span>' +
        '<span class="wait">' + esc(ago(r.created_at)) + '</span></div>' +
      (r.email ? '<div class="body"><p class="cmd">' + esc(r.email) + '</p></div>' : '') +
      (note ? '<div class="body"><p class="cmd" style="font-family:inherit">' + esc(note) + '</p></div>' : '') +
      '<div class="acts">' +
        '<button class="btn" data-rv="approved">' + esc(t().approve) + '</button>' +
        '<button class="btn soft spacer" data-rv="declined">' + esc(t().decline) + '</button>' +
      '</div></div>';
  }

  function loadRequests() {
    return jget('/api/access-requests').then(function (d) {
      // 只画等着的那些。已决的那一条不再是可以行动的东西，而通过之后
      // 它本来就以一条邀请的形式留在下面那张表里。
      var xs = (d.requests || []).filter(function (r) { return r.status === 'pending'; });
      $('#reqs').innerHTML = xs.map(reqCard).join('');
      // 入口那一行：几个人在等。一个都没有时整行藏起来，也收回去 ——
      // 下一个申请来的时候，它该以一行入口的样子出现，而不是自己摊开。
      $('#reqBox').hidden = !xs.length;
      if (!xs.length) $('#reqBox').open = false;
      var n = $('#reqN');
      n.setAttribute('data-en', xs.length + ' waiting');
      n.setAttribute('data-zh', xs.length + ' 个待处理');
      n.textContent = n.getAttribute('data-' + lang);
      $$('#reqs .ask').forEach(function (el) {
        $$('.btn[data-rv]', el).forEach(function (b) {
          b.onclick = function () {
            $$('.btn', el).forEach(function (x) { x.disabled = true; });
            jpost('/api/access-requests/decide',
              { id: parseInt(el.dataset.rid, 10), decision: b.dataset.rv })
              .then(function () {
                toast(b.dataset.rv === 'approved' ? t().reqOK : t().reqNo);
                // 通过会写出一条邀请，所以两张表一起重画。
                loadRequests(); loadInvites();
              })
              .catch(function (e) {
                $$('.btn', el).forEach(function (x) { x.disabled = false; });
                oops(e);
              });
          };
        });
      });
    }).catch(function () { /* 瞬时失败下轮再来，不要在页面上闪一条错误 */ });
  }

  /* ── 邀请 ────────────────────────────────────────────────────────── */
  function loadInvites() {
    jget('/api/invites').then(function (xs) {
      xs = xs || [];
      $('#invites').innerHTML = xs.length ? xs.map(function (i) {
        var kind = i.has_code ? t().inviteCode : (t().invitePre + ' ' + (i.github_login || ''));
        var state = i.used_at ? (t().inviteUsed + ' ' + (i.used_by_namespace || '')) : t().invitePending;
        return '<tr><td>' + esc(kind) + '</td><td>' + esc(fmt(i.created_at)) + '</td>' +
          '<td>' + esc(state) + '</td>' +
          '<td>' + (i.used_at ? '' : '<button class="act danger" data-i="' + i.id + '">' + esc(t().revoke) + '</button>') + '</td></tr>';
      }).join('') : '<tr><td colspan="4" class="tempty">' + esc(t().noInvites) + '</td></tr>';
      relabel();
      $$('#invites .act').forEach(function (b) {
        b.onclick = function () {
          confirmBox(t().revokeInviteT, t().revokeInviteM, t().revoke).then(function (ok) {
            if (!ok) return;
            jpost('/api/invites/revoke', { id: parseInt(b.dataset.i, 10) }).then(loadInvites).catch(oops);
          });
        };
      });
    }).catch(oops);
  }
  $('#iAdd').onclick = function () {
    formBox(t().newInvite, t().newInvite, [
      { key: 'login', label: t().inviteLogin, hint: t().invitePlaceholder }
    ]).then(function (v) {
      if (!v) return;
      var login = (v.login || '').trim();
      if (!login) return toast(t().inviteNeedLogin, true);
      jpost('/api/invites', { github_login: login })
        .then(function (r) { return r.json(); })
        .then(function () { toast(t().saved); loadInvites(); })
        .catch(oops);
    });
  };

  /* ── 好友 ────────────────────────────────────────────────────────── */
  function loadFriends() {
    jget('/api/friends').then(function (d) {
      var xs = d.friends || [];
      $('#friends').innerHTML = xs.length ? xs.map(function (f) {
        var ns = esc(f.namespace), state, act;
        if (f.status === 'accepted') {
          state = t().friendYes;
          act = '<button class="act danger" data-a="remove" data-ns="' + ns + '">' + esc(t().del) + '</button>';
        } else if (f.direction === 'incoming') {
          state = t().friendIn;
          act = '<button class="act" data-a="accept" data-ns="' + ns + '">' + esc(t().accept) + '</button>' +
                '<button class="act danger" data-a="decline" data-ns="' + ns + '">' + esc(t().decline) + '</button>';
        } else {
          state = t().friendOut;
          act = '<button class="act" data-a="remove" data-ns="' + ns + '">' + esc(t().withdraw) + '</button>';
        }
        return '<tr><td><b>' + ns + '</b></td><td>' + esc(state) + '</td>' +
          '<td>' + esc(day(f.since)) + '</td>' +
          '<td>' + act + '</td></tr>';
      }).join('') : '<tr><td colspan="4" class="tempty">' + esc(t().noFriends) + '</td></tr>';
      relabel();
      $$('#friends .act').forEach(function (b) {
        b.onclick = function () {
          var run = function () {
            jpost('/api/friends/' + b.dataset.a, { namespace: b.dataset.ns }).then(loadFriends).catch(oops);
          };
          if (b.dataset.a === 'remove') {
            confirmBox(t().removeFriendT, t().removeFriendM, t().del).then(function (ok) { if (ok) run(); });
          } else run();
        };
      });
    }).catch(oops);
  }
  $('#fAdd').onclick = function () {
    formBox(t().addFriend, t().send, [{ key: 'ns', label: t().friendNS, hint: 'octocat' }])
      .then(function (v) {
        if (!v || !v.ns) return;
        var ns = v.ns.trim().toLowerCase();
        fetch('/api/users/lookup?namespace=' + encodeURIComponent(ns)).then(function (r) {
          if (r.status === 404) throw new Error(ns);
          if (!r.ok) return r.text().then(function (x) { throw httpErr(r.status, x); });
          return jpost('/api/friends/request', { namespace: ns });
        }).then(function () { toast(t().saved); loadFriends(); }).catch(oops);
      });
  };

  /* ── 共享授权 ────────────────────────────────────────────────────── */
  function loadACL() {
    jget('/api/acl').then(function (d) {
      var xs = d.acl || [];
      $('#acl').innerHTML = xs.length ? xs.map(function (a) {
        // 权限那一列没了：每一份共享带的都是同一套（ADR 0007）。真正因人而异
        // 的只剩这一个开关，它接上去。
        return '<tr><td>' + esc(devName(a.device).label) + realHTML(devName(a.device)) + '</td><td>' + esc(a.grantee) + '</td>' +
          '<td><button class="sw' + (a.manage ? ' on' : '') + '" data-mg="' + a.id + '"' +
            ' data-dev="' + esc(a.device) + '" data-to="' + esc(a.grantee) + '"' +
            ' aria-pressed="' + (a.manage ? 'true' : 'false') + '"' +
            ' aria-label="' + esc(t().aclManage) + '"></button></td>' +
          '<td><button class="act danger" data-i="' + a.id + '">' + esc(t().revoke) + '</button></td></tr>';
      }).join('') : '<tr><td colspan="4" class="tempty">' + esc(t().noACL) + '</td></tr>';
      relabel();
      $$('#acl .act').forEach(function (b) {
        b.onclick = function () {
          jpost('/api/acl/revoke', { id: Number(b.dataset.i) }).then(loadACL).catch(oops);
        };
      });
      // 开这个开关等于把这台机器的审批、信任、规则和模式交出去，所以它问一句。
      // 关掉不问：收回权限不需要拦一道，拦了反而让人犹豫该不该收。
      $$('#acl .sw').forEach(function (b) {
        b.onclick = function () {
          var on = !b.classList.contains('on');
          var dev = b.dataset.dev, to = b.dataset.to;
          var go = function () {
            jpost('/api/acl/manage', { device: dev, grantee: to, manage: on })
              .then(loadACL).catch(oops);
          };
          if (!on) return go();
          confirmBox(t().aclManageOnT, t().aclManageOnM(devName(dev).label, to), t().aclManageOnYes)
            .then(function (ok) { if (ok) go(); });
        };
      });
    }).catch(oops);
  }
  $('#aAdd').onclick = function () {
    Promise.all([
      jget('/api/devices').catch(function () { return {}; }),
      jget('/api/namespaces').catch(function () { return {}; })
    ]).then(function (r) {
      var own = (r[0].devices || []).filter(function (x) { return x.shared !== true; })
        .map(function (x) { var label = x.alias || x.display_name || x.name; return { value: x.name, label: label + (x.device_id ? ' · ' + x.device_id.slice(0, 8) : '') }; });
      var nss = (r[1].namespaces || []).filter(function (n) { return n && n !== (me && me.namespace); });
      return formBox(t().shareDevice, t().share, [
        { key: 'device', label: t().shareDevice, options: own },
        { key: 'grantee', label: t().shareGrantee, options: nss },
        // 默认关。共享出去的是使用权，把这台机器的审批和规则也交出去是另一件事，
        // 得有人明确点一下才算数。
        { key: 'manage', label: t().aclManageField, hint: t().aclManageHint, check: true }
      ]);
    }).then(function (v) {
      if (!v || !v.device || !v.grantee) return;
      jpost('/api/acl', { device: v.device, grantee: v.grantee, manage: v.manage === true })
        .then(loadACL).catch(oops);
    }).catch(oops);
  };

  /* ── 审计 ────────────────────────────────────────────────────────── */
  function loadAudit() {
    jget('/api/audit').then(function (d) {
      var xs = d.audit || [];
      $('#audit').innerHTML = xs.length ? xs.map(function (a) {
        return '<tr><td>' + esc(fmt(a.ts)) + '</td><td>' + esc(a.device) + '</td>' +
          '<td class="mono">' + esc(a.event) + '</td></tr>';
      }).join('') : '<tr><td colspan="3" class="tempty">' + esc(t().noAudit) + '</td></tr>';
      relabel();
    }).catch(oops);
  }

  /* ── 下载安装 ────────────────────────────────────────────────────────
     链接一律指向 GitHub 的 latest 直链。这里以前会先去问 GitHub API 要版本
     和大小，但门户的 CSP（connect-src 'self'）从来不放行那次请求，页面一直
     走的就是直链，还每次留一条违规，所以删了。
     安卓卡在最前面且最大：手机是唯一没有别的入口的平台，你没法在手机上
     curl 一个安装脚本。 */
  var dlDone = false;
  function human(n) { if (!n) return ''; var m = n / 1048576; return m >= 1 ? m.toFixed(1) + ' MB' : Math.round(n / 1024) + ' KB'; }
  function loadDownloads() {
    if (dlDone) return;
    var GH = 'https://github.com/Daily-AC/wanctl', latest = GH + '/releases/latest/download';
    Promise.resolve(null)
      .then(function (rel) {
        var assets = (rel && rel.assets) || [];
        var asset = function (n) { return assets.filter(function (a) { return a.name === n; })[0]; };
        var url = function (n) { var a = asset(n); return a ? a.browser_download_url : latest + '/' + n; };
        // 与 scripts/release-targets.sh 同序；每个系统里 64 位在前。
        var NAMES = [
          ['wanctl-darwin-arm64.tar.gz', 'macOS · Apple silicon'], ['wanctl-darwin-amd64.tar.gz', 'macOS · Intel'],
          ['wanctl-linux-amd64.tar.gz', 'Linux · x86_64'], ['wanctl-linux-arm64.tar.gz', 'Linux · ARM64'],
          ['wanctl-linux-386.tar.gz', 'Linux · x86 32-bit'], ['wanctl-linux-arm.tar.gz', 'Linux · ARM 32-bit'],
          ['wanctl-linux-mipsle.tar.gz', 'Linux · MIPS LE'], ['wanctl-linux-mips.tar.gz', 'Linux · MIPS BE'],
          ['wanctl-windows-amd64.exe', 'Windows · x86_64'], ['wanctl-windows-386.exe', 'Windows · x86 32-bit'],
          ['wanctl-windows-arm64.exe', 'Windows · ARM64'],
          ['wanctl-android-arm64.tar.gz', 'Android · binary (ARM64)'], ['wanctl-android-arm.tar.gz', 'Android · binary (ARM 32-bit)'],
          ['wanctl-android-386.tar.gz', 'Android · binary (x86)'], ['wanctl-android-amd64.tar.gz', 'Android · binary (x86_64)']
        ];
        var apk = asset('wanctl-android-arm64.apk');
        var apkURL = apk ? apk.browser_download_url : latest + '/wanctl-android-arm64.apk';
        var alt = [['arm', 'ARM 32-bit'], ['386', 'x86'], ['amd64', 'x86_64']].map(function (p) {
          var n = 'wanctl-android-' + p[0] + '.apk', a = asset(n);
          return '<a href="' + esc(a ? a.browser_download_url : latest + '/' + n) + '">' + esc(p[1]) + '</a>';
        }).join(' · ');
        var origin = (me && me.relay_origin) || 'https://<your-relay>';
        var join = 'wanctl config set relay=' + origin + ' portal=' + location.origin + '\nwanctl';

        $('#dl').innerHTML =
          '<p class="lead"><a href="' + GH + '/releases" target="_blank" rel="noopener">' + esc(t().dlSource) + '</a>' +
            (rel && rel.tag_name ? ' · ' + esc(t().dlLatest) + ' <b>' + esc(rel.tag_name) + '</b>' : '') + '</p>' +
          '<div class="card" style="margin-top:20px"><h2>' + esc(t().dlPhone) + '</h2>' +
            '<p class="note">' + esc(t().dlPhoneSub) + '</p>' +
            '<p style="margin:14px 0 0"><a class="btn" href="' + esc(apkURL) + '">' + esc(t().dlApk) +
              (apk ? ' · ' + human(apk.size) : '') + '</a></p>' +
            '<p class="note" style="margin-top:14px">' + esc(t().dlApkAlt) + ' ' + alt + '</p></div>' +
          '<div class="card"><h2>' + esc(t().dlDesktop) + '</h2>' +
            '<p class="note">' + esc(t().dlDesktopSub) + '</p>' +
            '<p class="note" style="margin-top:14px">macOS / Linux</p>' +
            '<pre data-copy>' + esc('curl -fsSL ' + latest + '/install.sh | sh') + '</pre>' +
            '<p class="note">Windows (PowerShell)</p>' +
            '<pre data-copy>' + esc('irm ' + latest + '/install.ps1 | iex') + '</pre>' +
            '<p class="note">' + esc(t().dlJoin) + '</p>' +
            '<pre data-copy>' + esc(join) + '</pre></div>' +
          // 15 行全平台表默认折叠：99% 的人用上面那三行，这张表是给 MIPS 路由器那种人的。
          '<details class="card"><summary>' + esc(t().dlAll) + '</summary>' +
            '<table style="margin-top:14px"><tbody>' + NAMES.map(function (p) {
              var a = asset(p[0]);
              return '<tr><td>' + esc(p[1]) + '</td><td class="mono">' + esc(p[0]) + '</td>' +
                '<td>' + (a ? human(a.size) : '—') + '</td>' +
                '<td><a href="' + esc(url(p[0])) + '">↓</a></td></tr>';
            }).join('') + '</tbody></table></details>';
        $$('#dl pre[data-copy]').forEach(function (p) {
          // 标签内容就存在 data-copy 上，CSS 的 ::after 读它 —— 这样切语言
          // 和「已复制」回执都只是改一个属性。
          p.setAttribute('data-copy', t().copy);
          p.onclick = function () {
            if (navigator.clipboard) navigator.clipboard.writeText(p.textContent.trim());
            p.setAttribute('data-copy', t().copied);
            setTimeout(function () { p.setAttribute('data-copy', t().copy); }, 1400);
          };
        });
        dlDone = true;
      });
  }

  /* ── 更新日志 ────────────────────────────────────────────────────── */
  var clDone = false;
  function loadChangelog() {
    if (clDone) return;
    jget('/api/releases').then(function (d) {
      var rs = d.releases || [];
      $('#cl').innerHTML = rs.map(function (r, i) {
        return '<details class="card"' + (i === 0 ? ' open' : '') + '>' +
          '<summary><b>' + esc(r.version) + '</b>' +
          (i === 0 ? ' <span class="dim">· ' + esc(t().current) + '</span>' : '') + '</summary>' +
          '<div class="md">' + md(r.body || '') + '</div></details>';
      }).join('');
      clDone = true;
    }).catch(oops);
  }

  /* 极小 markdown 渲染器：段落、h1–h4、围栏与行内代码、粗斜体、链接、
     有序无序列表、引用、分隔线。输入一律先转义。 */
  function md(src) {
    var lines = ('' + src).replace(/\r\n/g, '\n').split('\n'), out = '', i = 0;
    var eH = function (s) { return s.replace(/[&<>"]/g, function (c) { return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]; }); };
    // 名字和这几条守卫的形状被 security_test.go 盯着 —— 那是一道防止有人
    // 重写渲染器时把 URL 白名单静默丢掉的栅栏，改名之前先改那个测试。
    var mdSafeHref = function (s) {
      s = s.trim();
      if (/^https?:\/\/[^\s]+$/i.test(s)) return s;
      if (!s || /[\s\\]/.test(s) || s.startsWith('//') || /^[a-z][a-z0-9+.-]*:/i.test(s)) return '';
      return s;
    };
    var inl = function (s) {
      s = eH(s)
        .replace(/`([^`]+?)`/g, '<code>$1</code>')
        .replace(/\*\*([^*]+?)\*\*/g, '<strong>$1</strong>')
        .replace(/\*([^*]+?)\*/g, '<em>$1</em>');
      return s.replace(/\[([^\]]+?)\]\(([^)]+?)\)/g, function (_, l, h) {
        var safe = mdSafeHref(h);
        return safe ? '<a href="' + safe + '" target="_blank" rel="noopener noreferrer">' + l + '</a>' : l;
      });
    };
    while (i < lines.length) {
      var l = lines[i];
      // 围栏不认列首那一条：发布说明里的代码块几乎都缩在某个列表项底下，
      // 而缩进过的围栏以前会掉进段落分支，被行内代码那条正则啃成
      // 「两个字面反引号 + 一段行内 code」—— 甲方手机上看到的就是那个。
      var f = /^[ \t]*```/.exec(l);
      if (f) {
        var pad = f[0].length - 3, code = ''; i++;
        var strip = new RegExp('^[ \\t]{0,' + pad + '}');
        while (i < lines.length && !/^[ \t]*```/.test(lines[i])) code += lines[i++].replace(strip, '') + '\n';
        i++; out += '<pre><code>' + eH(code.replace(/\n$/, '')) + '</code></pre>'; continue;
      }
      if (/^---+\s*$/.test(l)) { out += '<hr>'; i++; continue; }
      var h = /^(#{1,4})\s+(.*)$/.exec(l);
      if (h) { out += '<h' + h[1].length + '>' + inl(h[2]) + '</h' + h[1].length + '>'; i++; continue; }
      if (l.indexOf('> ') === 0) {
        var q = '';
        while (i < lines.length && lines[i].indexOf('> ') === 0) q += lines[i++].slice(2) + '\n';
        out += '<blockquote>' + inl(q.trim()).replace(/\n/g, '<br>') + '</blockquote>'; continue;
      }
      if (/^[-*]\s+/.test(l)) {
        var ul = '';
        while (i < lines.length && /^[-*]\s+/.test(lines[i])) ul += '<li>' + inl(lines[i++].replace(/^[-*]\s+/, '')) + '</li>';
        out += '<ul>' + ul + '</ul>'; continue;
      }
      if (/^\d+\.\s+/.test(l)) {
        var ol = '';
        while (i < lines.length && /^\d+\.\s+/.test(lines[i])) ol += '<li>' + inl(lines[i++].replace(/^\d+\.\s+/, '')) + '</li>';
        out += '<ol>' + ol + '</ol>'; continue;
      }
      if (l.trim() === '') { i++; continue; }
      var p = l; i++;
      while (i < lines.length && lines[i].trim() !== '' && !/^([ \t]*```|#{1,4}\s|>\s|[-*]\s|\d+\.\s|---+\s*$)/.test(lines[i])) p += '\n' + lines[i++];
      out += '<p>' + inl(p).replace(/\n/g, '<br>') + '</p>';
    }
    return out;
  }

  /* ── 配对深链（从 AI 的拒绝消息里点进来） ─────────────────────────── */
  // 链接里的四个参数够画出这张卡的内容，画不出它的状态。设备那边只有三种
  // 可能：还在等人答（pending_pairings 里有这个指纹）、已经被信过了
  // （trusted 里有）、或者这条已经不在了（过期、被拒、从来没有过）。以前
  // 三种情况画的是同一张两个按钮的卡 —— 人按完「信任并继续」，回头再点一次
  // 同一条链接，看见的还是那两个按钮，要等他再按一次、设备回 404，门户才肯
  // 说这条已经没了。现在一打开就去设备状态里认一次，按认出来的那种画。
  // （点下去才发现被别处答掉的那条路照旧留着，见 answer 里的 404 分支。）
  // 同一个标签页里可以接连点开两条配对链接。那两趟状态查询谁先回来是网络说了
  // 算，不加这个世代号，先开那条的答案就可能落在后开那条的浮层上 —— 把一条
  // 还活着的请求画成「已经信任过了」，人就再也按不到那两个按钮了。
  var pairGen = 0;
  function showPair(p) {
    var gen = ++pairGen;
    var yes = $('#pairYes'), no = $('#pairNo');
    // 这张浮层是复用的，上一次可能已经把它收成了单个「知道了」。
    yes.hidden = no.hidden = false;
    yes.innerHTML = yes.getAttribute('data-' + lang);
    no.innerHTML = no.getAttribute('data-' + lang);
    // 状态还在路上的那几百毫秒里，按钮留在原地但按不下去。先画两个按钮、
    // 再抽掉一个，那一下闪动读起来像门户自己拿不定主意。
    yes.disabled = no.disabled = true;
    $('#pairM').textContent = t().pairMsg;
    $('#pairKV').innerHTML =
      '<dt>' + esc(t().kDevice) + '</dt><dd>' + esc(devName(p.device).label) + realHTML(devName(p.device)) + '</dd>' +
      '<dt>' + esc(t().kController) + '</dt><dd>' + esc(p.label || p.name || '—') + '</dd>' +
      '<dt>' + esc(t().kFP) + '</dt><dd>' + esc(p.fp) + '</dd>';
    $('#pair').classList.add('show');
    var answer = function (v) {
      yes.disabled = no.disabled = true;
      jpost('/api/devices/pair', { device: p.device, fp: p.fp, verdict: v }).then(function () {
        hidePair();
        toast(v === 'y' ? t().trustedNow : t().refusedPair, v === 'n');
        setTimeout(function () { try { window.close(); } catch (_) {} }, 1400);
      }).catch(function (e) {
        // 打开的时候还在等，按下去的时候已经被别处答掉了 —— 手机上答过、
        // 或者另一个标签页答过。设备回 404 就是「这条已经不在了」：收掉
        // 浮层，剩下那一句话，而不是把两个按钮重新点亮再让人点一遍
        // （issue #79：那是一张关不掉的浮层，盖住底下真的待审批清单）。
        if (e && e.status === 404) { hidePair(); return oops(e); }
        yes.disabled = no.disabled = false;
        oops(e);
      });
    };
    yes.onclick = function () { answer('y'); };
    no.onclick = function () { answer('n'); };
    // 没有可答的了：一句话加一个「知道了」。同一份键值块留着 —— 人是为了
    // 核对指纹点进来的，「已经信过了」得指着那串指纹说，才算说清楚。
    var settled = function (msg) {
      $('#pairM').textContent = msg;
      yes.hidden = true;
      no.hidden = false;
      no.disabled = false;
      no.textContent = t().ok;
      no.onclick = hidePair;
    };
    var askable = function () { yes.disabled = no.disabled = false; };
    // 谁能发这把钥匙，是设备主人说了算（后端 requireDeviceConsole 同样强制）。
    // 被授予方拿到的是使用权，不是发钥匙的权力 —— 所以别先把按钮给他，
    // 等点下去才回一句 403：那读起来像门户坏了，而不像「这本来就不归你管」。
    // 这一句在三种状态之前：转给设备主人这件事，不因为那条配对是死是活而变。
    var gate = function () {
      var m = devMeta[p.device];
      if (!m || !m.shared) return false;
      settled(t().pairOwnerOnly(m.owner || '—'));
      return true;
    };
    var resolve = function () {
      if (gate()) return;
      // 设备页那份快照里就有答案，不必新开一个接口：待答的配对在
      // pending_pairings，已经信过的在 trusted，两处都没有就是没了。
      jget('/api/devices/console?device=' + encodeURIComponent(p.device)).then(function (st) {
        // 这一趟回来时浮层可能已经关了，或者换成了另一条链接的那张。
        if (gen !== pairGen || !$('#pair').classList.contains('show')) return;
        var holds = function (xs) {
          return (xs || []).some(function (x) { return x && x.fp === p.fp; });
        };
        if (holds(st.pending_pairings)) return askable();
        if (holds(st.trusted)) return settled(t().pairAlready);
        settled(t().ePairGone);
      }).catch(function () {
        // 问不到设备（离线、掉线、身份变了）跟「这条配对没了」是两回事，
        // 别拿前者当后者讲。把两个按钮还回去让人点：真没了，设备会回 404，
        // 上面那一句照样会说出来。
        if (gen === pairGen && $('#pair').classList.contains('show')) askable();
      });
    };
    if (devMeta[p.device] !== undefined) resolve();
    else loadDevices().then(resolve, resolve);
  }
  function hidePair() {
    $('#pair').classList.remove('show');
    if (location.hash.indexOf('#pair') === 0) history.replaceState(null, '', '#devices');
  }
  // 这是四张浮层里唯一一张没有出口的：确认框和表单都吃 Esc，它不吃。一张
  // 从链接里画出来的、答不掉也关不掉的浮层，会一直盖在待审批清单上 —— 人
  // 去点底下那张卡，点到的是遮罩，三次都没有任何请求发出去（issue #79）。
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape' && $('#pair').classList.contains('show')) hidePair();
  });

  /* ── 路由 ────────────────────────────────────────────────────────── */
  function showView(v) {
    $$('.view').forEach(function (x) { x.classList.toggle('show', x.dataset.view === v); });
    // 换屏时把执行模式菜单收起来：它是绝对定位在设备标题行上的，
    // 那一行一藏，开着的菜单就成了一块无主的浮层。
    modeMenu(false);
  }
  function go(v) {
    var h = '#' + v;
    if (location.hash !== h) history.pushState(null, '', h);
    route();
  }
  function route() {
    var h = location.hash;
    if (h.indexOf('#pair?') === 0) {
      closeDevice(); showView('devices');
      var q = new URLSearchParams(h.slice('#pair?'.length));
      var p = { device: q.get('device') || '', fp: q.get('fp') || '', name: q.get('name') || '', label: q.get('label') || '' };
      if (p.device && p.fp) showPair(p);
      return;
    }
    if (h.indexOf('#device/') === 0) {
      var rest = h.slice('#device/'.length);
      var settings = /\/settings$/.test(rest);
      var name = decodeURIComponent(settings ? rest.slice(0, -'/settings'.length) : rest);
      if (cur !== name) openDevice(name);
      // 共享给你的那台设备没有「设备设置」这一屏：那一页从上到下都是设备主人
      // 的开关（改别名、通知、解除设备），中继对它们一律 403。
      // 以前这里照样切过去，而 openDevice 对共享设备是提前返回的 —— 它根本
      // 没走到 loadDeviceSettings，于是那一屏上留着的是**上一台**设备的名字、
      // 别名与通知卡片，还有一枚「解除设备」。用户点齿轮看见别人那台
      // 机器的设置，就是这么来的。按门户已有的做法（allowedSet 把非管理员从
      // 邀请退回令牌）退回设备页，地址一并改掉，收藏和刷新才落在同一屏。
      if (settings && (devMeta[name] || {}).shared) {
        history.replaceState(null, '', '#device/' + encodeURIComponent(name));
        showView('device');
        return;
      }
      // 设备的待审批要接着轮询，所以进它的设置页时不断开连接，只换显示的那一屏。
      showView(settings ? 'devsettings' : 'device');
      return;
    }
    // 设置有自己的地址：刷新、后退、把链接发给自己都该回到同一页。
    if (h.indexOf('#settings') === 0) {
      closeDevice();
      // '#settings' 和 '#settings/' 切完都是空串，那就是清单那一级。
      openSheet(h.slice('#settings/'.length));
      return;
    }
    closeDevice();
    showView('devices');
    refreshAsks();
  }
  window.addEventListener('hashchange', route);
  $('#home').onclick = function () { go('devices'); };

  /* 语言切换后重画所有 JS 生成的内容 */
  function repaint() {
    if (cur) paintDeviceVersions(devRow(cur) || {});
    if (cur && lastState) applyState(lastState);
    else renderDevices();
    $('#dsAliasIn').placeholder = t().aliasNone;
    dlDone = false; clDone = false;
    if ($('[data-view="settings"]').classList.contains('show') && setLoaders[curSet]) {
      if (curSet === 'downloads') loadDownloads(); else setLoaders[curSet]();
    }
  }
  $('#lang').onclick = function () { applyLang(lang === 'en' ? 'zh' : 'en'); };

  /* ── 启动 ────────────────────────────────────────────────────────── */
  var saved = null;
  try { saved = localStorage.getItem('wanctl.lang'); } catch (_) {}
  applyLang(saved === 'zh' || saved === 'en' ? saved
    : (navigator.language || '').toLowerCase().indexOf('zh') === 0 ? 'zh' : 'en');

  // 路由要等身份到手：allowedSet 靠 me.role 判断，me 还是 null 时
  // #settings/invites 会被放行，那正是 issue #10 那个洞。
  var whoami = jget('/api/me').then(function (m) {
    me = m;
    paintWho(m);
    if (m.role === 'admin') $('#sInvites').hidden = false;
    if (m.mail) $('#sEmail').hidden = false;
  }).catch(function (e) {
    // 页面本身是门后面的，正常走不到这里；开着的旧标签页在门立起来之后
    // 刷新数据时会碰到，送它去门页。
    if (e && e.status === 403 && ('' + e.message).trim() === 'email-required') {
      location.href = '/auth/email?next=%2F';
      return;
    }
    $('#who').hidden = false;
    $('#whoName').textContent = t().notSignedIn;
  });

  function paintWho(m) {
    var login = m.login || m.identity || '';
    $('#who').hidden = false;
    // 显示名优先（GitHub 的 name），没有就用登录名。
    $('#whoName').textContent = m.name || login || '—';
    $('#whoName').title = login;
    // 命名空间是从登录名推出来的，通常就是它。只有不一致时才值得占一格。
    var ns = m.namespace || '';
    var differs = ns && login && ns.toLowerCase() !== login.toLowerCase();
    $('#ns').hidden = !differs;
    if (differs) $('#ns').textContent = ns;
    // 字母章 + 头像。09-05 甲方推翻了 #14 里「整块删掉」的决定，头像回来了：
    // CSP 现在只多放行 avatars.githubusercontent.com 这一个源。
    // 字母始终画在底下，头像盖上去 —— 图没到、加载失败、或者 header(SSO)
    // 模式没有头像时，露出来的就是字母，中间不发生任何位移。
    $('#avaLtr').textContent = (login || ns || '?').charAt(0);
    var img = $('#avaImg');
    img.hidden = true;
    if (m.avatar_url) {
      // 先藏后显：src 一赋值就开始加载，失败的那一路要连碎图标都不给看见。
      img.onload = function () { img.hidden = false; };
      img.onerror = function () { img.hidden = true; };
      img.src = m.avatar_url;
    } else {
      img.removeAttribute('src');
    }
  }

  // 版本徽章是外壳的一部分，不是更新日志页的一部分，所以在启动时填。
  jget('/api/releases').then(function (d) {
    if (d && d.current) { $('#ver').textContent = d.current; $('#ver').hidden = false; }
  }).catch(function () {});

  Promise.all([loadDevices(), whoami]).then(route);
  setInterval(function () { if (!cur) refreshAsks(); }, 4000);
})();
