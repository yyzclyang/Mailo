package ui

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"
	"mailo/internal/netx"
	"mailo/internal/platform/macos"
	"mailo/internal/render"
	"mailo/internal/sample"
	"mailo/internal/store"
	msync "mailo/internal/sync"
)

func makeVerificationTestApp(t *testing.T, accounts []*sample.Account) (*PrototypeApp, *[]string, *sync.Mutex) {
	t.Helper()
	app := NewPrototypeApp(store.NewPrefsStore(t.TempDir()))
	var (
		clipMu sync.Mutex
		copied []string
	)
	app.mu.Lock()
	app.state.Accounts = accounts
	app.state.Groups = nil
	if len(accounts) > 0 {
		app.state.SelectedAccountID = accounts[0].ID
		if f := accounts[0].FirstSelectableFolder(); f != nil {
			app.state.SelectedFolder = f.Name
		}
	}
	app.state.clearSelectionAndPending()
	app.listSelected = -1
	app.windowActive = true
	app.copiedCodeDuration = 2 * time.Second
	app.writeClipboardFn = func(code string) error {
		clipMu.Lock()
		copied = append(copied, code)
		clipMu.Unlock()
		return nil
	}
	app.mu.Unlock()
	return app, &copied, &clipMu
}

func TestVerificationCodeTruthTableAndHTMLVisibility(t *testing.T) {
	now := time.Now()
	mkEmail := func(uid uint32, subject, snippet, plain, html string, cached bool) *sample.Email {
		return &sample.Email{
			Key: sample.MessageKey{
				AccountID:   "acc-1",
				FolderName:  "INBOX",
				UIDValidity: 10,
				UID:         uid,
			},
			FromName:   "安全中心",
			FromAddr:   "noreply@example.com",
			To:         "me@example.com",
			Subject:    subject,
			Snippet:    snippet,
			PlainText:  plain,
			HTML:       html,
			ReceivedAt: now.Add(-time.Duration(uid) * time.Minute),
			Unread:     true,
			BodyCached: cached,
		}
	}

	eSubjOnly := mkEmail(1, "你的登录验证码是 038261", "", "请尽快完成本次验证。", "", true)
	eSame := mkEmail(2, "你的登录验证码是 038261", "", "你的登录验证码是 038261，五分钟内有效。", "", true)
	eBodyOnly := mkEmail(3, "你的登录验证码", "摘要里有验证码 999999", "登录码为 A7b9K2", "", false)
	eConflictDiff := mkEmail(4, "你的登录验证码是 038261", "", "新的验证码是 5678", "", true)
	eConflictBodyMulti := mkEmail(5, "你的登录验证码是 038261", "", "旧验证码 038261，新验证码 5678", "", true)
	eSubjMulti := mkEmail(6, "旧验证码 1234，新验证码 5678", "", "你的验证码是 038261", "", true)
	eBodyMulti := mkEmail(7, "登录验证通知", "", "旧验证码 1234，新验证码 5678", "", true)
	eHTMLVisible := mkEmail(8, "登录验证", "", "旧纯文本验证码 1111", `<html><body><div style="display:none">验证码 1234</div><p>你的验证码是 5678</p></body></html>`, false)
	eHTMLVisible.SimulatedDelayMs = 10
	eHTMLFail := mkEmail(9, "你的登录验证码是 038261", "", "", `<html><body><p>你的验证码是 5678</p></body></html>`, false)
	eHTMLFail.SimulatedDelayMs = 10

	acc := &sample.Account{
		ID:          "acc-1",
		DisplayName: "测试邮箱",
		Email:       "me@example.com",
		Enabled:     true,
		Folders: []*sample.Folder{
			{
				Name:        "INBOX",
				DisplayName: "收件箱",
				UIDValidity: 10,
				Emails:      []*sample.Email{eSubjOnly, eSame, eBodyOnly, eConflictDiff, eConflictBodyMulti, eSubjMulti, eBodyMulti, eHTMLVisible, eHTMLFail},
			},
		},
	}
	app, copied, clipMu := makeVerificationTestApp(t, []*sample.Account{acc})

	// 1. 未打开邮件前，列表只认主题，绝不从摘要（Snippet）抽码。
	if code, ok := app.listVerificationCode(eBodyOnly, eBodyOnly.Key, eBodyOnly.Subject); ok || code != "" {
		t.Fatalf("主题无码但摘要含码时列表不应出现按钮: code=%q ok=%v", code, ok)
	}
	if code, ok := app.listVerificationCode(eSubjMulti, eSubjMulti.Key, eSubjMulti.Subject); ok || code != "" {
		t.Fatalf("主题多码时列表不应出现按钮: code=%q ok=%v", code, ok)
	}
	if code, ok := app.listVerificationCode(eSubjOnly, eSubjOnly.Key, eSubjOnly.Subject); !ok || code != "038261" {
		t.Fatalf("主题单码应可复制 038261: code=%q ok=%v", code, ok)
	}

	// 2. 主题含 038261 + 正文无其他码 -> 列表和阅读区都可复制 038261。
	app.selectEmail(eSubjOnly)
	app.mu.Lock()
	_, rCode, rOk := app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !rOk || rCode != "038261" {
		t.Fatalf("主题有码正文无码时阅读区应沿用 038261: code=%q ok=%v", rCode, rOk)
	}

	// 3. 主题与正文同码 -> 两边都可复制 038261。
	app.selectEmail(eSame)
	app.mu.Lock()
	_, rCode, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !rOk || rCode != "038261" {
		t.Fatalf("主题与正文同码时阅读区应可复制 038261: code=%q ok=%v", rCode, rOk)
	}

	// 4. 主题无码 + 正文唯一混合码 -> 列表无按钮，阅读区保留大小写 A7b9K2。
	app.selectEmail(eBodyOnly)
	app.mu.Lock()
	_, rCode, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !rOk || rCode != "A7b9K2" {
		t.Fatalf("仅正文含混合码时阅读区应返回 A7b9K2: code=%q ok=%v", rCode, rOk)
	}
	if _, ok := app.listVerificationCode(eBodyOnly, eBodyOnly.Key, eBodyOnly.Subject); ok {
		t.Fatal("打开过仅正文含码的邮件后，列表仍不应出现复制按钮")
	}

	// 5. 主题含 038261 + 正文含 5678 -> 触发冲突，阅读区无按钮且隐藏列表原按钮。
	if code, ok := app.listVerificationCode(eConflictDiff, eConflictDiff.Key, eConflictDiff.Subject); !ok || code != "038261" {
		t.Fatalf("打开前列表应按主题显示 038261: code=%q ok=%v", code, ok)
	}
	app.selectEmail(eConflictDiff)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("主题与正文码不一致时阅读区不应显示按钮")
	}
	if _, ok := app.listVerificationCode(eConflictDiff, eConflictDiff.Key, eConflictDiff.Subject); ok {
		t.Fatal("发现冲突后列表原按钮应立即隐藏")
	}

	// 6. 主题含 038261 + 正文同时含 038261 和 5678 -> 同样触发冲突并隐藏列表按钮。
	app.selectEmail(eConflictBodyMulti)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("主题单码正文多码时阅读区不应显示按钮")
	}
	if _, ok := app.listVerificationCode(eConflictBodyMulti, eConflictBodyMulti.Key, eConflictBodyMulti.Subject); ok {
		t.Fatal("主题单码正文多码时应隐藏列表原按钮")
	}

	// 7. 主题多码 / 正文多码 -> 两边均无按钮。
	app.selectEmail(eSubjMulti)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("主题多码时阅读区不应显示按钮")
	}
	app.selectEmail(eBodyMulti)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("正文多码时阅读区不应显示按钮")
	}

	// 8. HTML 邮件严格以实际展示 HTML 为准（忽略不同步的 text/plain 和隐藏 preheader），且需等 finishHTMLLoad(ok=true) 才显示。
	app.selectEmail(eHTMLVisible)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		readyToShow := !app.state.BodyLoading && app.state.BodyHTMLMode
		app.mu.Unlock()
		if readyToShow {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	app.mu.Lock()
	genHTML := app.state.BodyLoadGen
	_, _, beforeShownOk := app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if beforeShownOk {
		t.Fatal("HTML 正文尚未通过 finishHTMLLoad 展示成功前不应提前显示阅读区按钮")
	}
	app.finishHTMLLoad(genHTML, eHTMLVisible.Key, true)
	app.mu.Lock()
	_, rCode, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !rOk || rCode != "5678" {
		t.Fatalf("HTML 邮件展示成功后应以可见 HTML 为准返回 5678: code=%q ok=%v", rCode, rOk)
	}

	// 9. HTML 渲染失败（finishHTMLLoad ok=false）：阅读区清空按钮且不记为冲突，列表原主题按钮仍可用。
	app.selectEmail(eHTMLFail)
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		readyToShow := !app.state.BodyLoading && app.state.BodyHTMLMode
		app.mu.Unlock()
		if readyToShow {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	app.mu.Lock()
	genFail := app.state.BodyLoadGen
	app.mu.Unlock()
	app.finishHTMLLoad(genFail, eHTMLFail.Key, false)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("HTML 正文加载失败时阅读区不应显示按钮")
	}
	if code, ok := app.listVerificationCode(eHTMLFail, eHTMLFail.Key, eHTMLFail.Subject); !ok || code != "038261" {
		t.Fatalf("HTML 正文加载失败不应误记为冲突，列表原主题按钮应保持可用: code=%q ok=%v", code, ok)
	}

	// 10. 复制成功写入完整前导零与大小写，并测试连续点击不提前清旧反馈及失败 Toast。
	app.mu.Lock()
	app.copiedCodeDuration = 120 * time.Millisecond
	app.mu.Unlock()
	app.copyVerificationCode(codeCopyList, eHTMLFail.Key, "038261")
	time.Sleep(70 * time.Millisecond)
	app.copyVerificationCode(codeCopyList, eHTMLFail.Key, "038261")
	time.Sleep(70 * time.Millisecond) // 此时第一次 120ms 定时器已到期，但第二次尚未到期。
	app.mu.Lock()
	stillCopied := app.isCodeCopiedLocked(codeCopyList, eHTMLFail.Key)
	app.mu.Unlock()
	if !stillCopied {
		t.Fatal("连续点击时第一次反馈到期不应提前清掉第二次的对勾反馈")
	}
	time.Sleep(100 * time.Millisecond)
	app.mu.Lock()
	afterExpire := app.isCodeCopiedLocked(codeCopyList, eHTMLFail.Key)
	app.mu.Unlock()
	if afterExpire {
		t.Fatal("反馈到期后应自动恢复原状")
	}
	clipMu.Lock()
	gotCopied := append([]string(nil), (*copied)...)
	clipMu.Unlock()
	if len(gotCopied) != 2 || gotCopied[0] != "038261" || gotCopied[1] != "038261" {
		t.Fatalf("剪贴板写入次数或内容异常: %v", gotCopied)
	}

	// 模拟剪贴板写入失败：提示「复制失败，请重试」且不显示对勾、不泄露验证码。
	app.mu.Lock()
	app.writeClipboardFn = func(string) error { return errors.New("pasteboard busy") }
	app.pendingToast = ""
	app.mu.Unlock()
	app.copyVerificationCode(codeCopyList, eHTMLFail.Key, "038261")
	app.mu.Lock()
	toast := app.pendingToast
	copiedOnErr := app.isCodeCopiedLocked(codeCopyList, eHTMLFail.Key)
	app.mu.Unlock()
	if toast != "复制失败，请重试" || strings.Contains(toast, "038261") || copiedOnErr {
		t.Fatalf("剪贴板写入失败反馈异常: toast=%q copied=%v", toast, copiedOnErr)
	}
}

func TestListCopyButtonPreservesSelectionFocusDwellAndHandlesTopInsertAndSameUID(t *testing.T) {
	now := time.Now()
	alpha := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 100},
		FromName:   "甲方",
		FromAddr:   "alpha@example.com",
		To:         "me@example.com",
		Subject:    "周会纪要",
		PlainText:  "这是正在阅读的甲邮件正文。",
		ReceivedAt: now.Add(-1 * time.Minute),
		Unread:     true,
		BodyCached: true,
	}
	beta := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 101},
		FromName:   "示例服务",
		FromAddr:   "login@example.com",
		To:         "me@example.com",
		Subject:    "你的登录验证码是 038261",
		PlainText:  "未打开的正文不应被读取",
		ReceivedAt: now.Add(-2 * time.Minute),
		Unread:     true,
		BodyCached: false,
	}
	gamma := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 102},
		FromName:   "冲突发件人",
		FromAddr:   "conflict@example.com",
		To:         "me@example.com",
		Subject:    "你的登录验证码是 123456",
		PlainText:  "你的登录验证码是 654321",
		ReceivedAt: now.Add(-3 * time.Minute),
		Unread:     true,
		BodyCached: true,
	}
	otherAccSameUID := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-2", FolderName: "INBOX", UIDValidity: 1, UID: 102},
		FromName:   "另一邮箱",
		FromAddr:   "other@example.com",
		To:         "other-me@example.com",
		Subject:    "你的登录验证码是 123456",
		PlainText:  "这是邮箱二同 UID 的邮件。",
		ReceivedAt: now.Add(-1 * time.Minute),
		Unread:     true,
		BodyCached: false,
	}

	acc1 := &sample.Account{
		ID:          "acc-1",
		DisplayName: "邮箱一",
		Email:       "me@example.com",
		Enabled:     true,
		Folders: []*sample.Folder{
			{Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, UnreadCount: 3, UnreadKnown: true, Emails: []*sample.Email{alpha, beta, gamma}},
		},
	}
	acc2 := &sample.Account{
		ID:          "acc-2",
		DisplayName: "邮箱二",
		Email:       "other-me@example.com",
		Enabled:     true,
		Folders: []*sample.Folder{
			{Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, UnreadCount: 1, UnreadKnown: true, Emails: []*sample.Email{otherAccSameUID}},
		},
	}

	app, copied, clipMu := makeVerificationTestApp(t, []*sample.Account{acc1, acc2})
	app.mu.Lock()
	app.dwellDuration = 10 * time.Second // 保持运行中以验证复制乙时不取消甲的已读计时器
	app.mu.Unlock()

	var listFocused bool
	view := mygoui.NewTester(func(c *mygoui.Context) {
		app.view(c)
		listFocused = app.listState.FocusWithin(c)
	}, 1280, 800)

	// 1. 点击选中甲邮件，确认阅读区打开甲、列表聚焦、甲的 dwell 计时器启动。
	if err := view.Click("周会纪要"); err != nil {
		t.Fatalf("点击甲邮件失败: %v", err)
	}
	if app.listSelected != 0 || app.state.SelectedEmail() == nil || app.state.SelectedEmail().Key != alpha.Key {
		t.Fatalf("应选中甲邮件，实际 listSelected=%d selected=%v", app.listSelected, app.state.SelectedEmail())
	}
	if !listFocused {
		t.Fatal("选中甲邮件后列表应持有键盘焦点")
	}
	app.mu.Lock()
	dwellGenBefore := app.dwellGen
	dwellActiveBefore := app.dwellTimer != nil
	app.mu.Unlock()
	if !dwellActiveBefore {
		t.Fatal("选中未读甲邮件后应启动已读计时器")
	}

	// 2. 点击乙邮件行的复制图标：应复制乙的 038261，且不影响甲的选中、阅读内容、已读计时与列表焦点。
	copyBtnRect, ok := view.Find("复制验证码 038261")
	if !ok {
		t.Fatal("列表中应找到乙邮件的复制验证码图标")
	}
	cx, cy := copyBtnRect.X+copyBtnRect.W/2, copyBtnRect.Y+copyBtnRect.H/2
	view.Press(cx, cy)
	// 按下鼠标瞬间也不得改变选中行！
	if app.listSelected != 0 {
		t.Fatalf("按下复制图标瞬间不应改变列表选中行，实际 listSelected=%d", app.listSelected)
	}
	view.Release(cx, cy)

	clipMu.Lock()
	gotCopied := append([]string(nil), (*copied)...)
	clipMu.Unlock()
	if len(gotCopied) != 1 || gotCopied[0] != "038261" {
		t.Fatalf("点击乙复制图标后应复制 038261，实际=%v", gotCopied)
	}
	if app.listSelected != 0 || app.state.SelectedEmail() == nil || app.state.SelectedEmail().Key != alpha.Key {
		t.Fatalf("点击乙复制图标不应改变甲的选中状态: listSelected=%d selected=%v", app.listSelected, app.state.SelectedEmail())
	}
	if !beta.Unread || beta.BodyCached {
		t.Fatalf("点击乙复制图标不应标乙为已读或下载乙正文: unread=%v cached=%v", beta.Unread, beta.BodyCached)
	}
	app.mu.Lock()
	dwellGenAfter := app.dwellGen
	dwellActiveAfter := app.dwellTimer != nil
	app.mu.Unlock()
	if dwellGenAfter != dwellGenBefore || !dwellActiveAfter {
		t.Fatalf("点击乙复制图标不应打断甲的已读计时器: before=(%d,%v) after=(%d,%v)", dwellGenBefore, dwellActiveBefore, dwellGenAfter, dwellActiveAfter)
	}
	if !listFocused {
		t.Fatal("点击乙复制图标不应抢走列表焦点")
	}

	// 3. 点完复制立刻按 ↓ 键：应从甲(0)移动到乙(1)，而不是从乙(1)跳到丙(2)。
	view.KeyDown(mygoui.KeyDown)
	view.KeyUp(mygoui.KeyDown)
	if app.listSelected != 1 || app.state.SelectedEmail() == nil || app.state.SelectedEmail().Key != beta.Key {
		t.Fatalf("按 ↓ 键应从原来选中的甲移动到乙(1)，实际 listSelected=%d selected=%v", app.listSelected, app.state.SelectedEmail())
	}

	// 4. 向顶部插入新邮件后，再点乙的复制按钮仍应复制乙的 038261（不串行）。
	topNew := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 200},
		FromName:   "新邮件",
		FromAddr:   "new@example.com",
		To:         "me@example.com",
		Subject:    "你的登录验证码是 777888",
		PlainText:  "新邮件正文",
		ReceivedAt: now,
		Unread:     true,
		BodyCached: false,
	}
	app.mu.Lock()
	app.state.ReceiveNewEmails("acc-1", "INBOX", []*sample.Email{topNew}, true)
	app.mu.Unlock()
	view.Frame()

	betaRectAfter, ok := view.Find("复制验证码 038261")
	if !ok {
		t.Fatal("顶部插入新邮件后仍应找到乙邮件的复制按钮")
	}
	view.ClickAt(betaRectAfter.X+betaRectAfter.W/2, betaRectAfter.Y+betaRectAfter.H/2)
	clipMu.Lock()
	last := (*copied)[len(*copied)-1]
	clipMu.Unlock()
	if last != "038261" {
		t.Fatalf("新邮件插入顶部后点击乙的按钮应仍复制 038261，实际=%q", last)
	}

	// 5. 邮箱一中打开冲突邮件 gamma（UID=102）后隐藏列表按钮；切换搜索和未读后仍保持隐藏；
	//    但邮箱二同 UID=102 的邮件完全不受影响。
	app.selectEmail(gamma)
	view.Frame()
	if _, ok := view.Find("复制验证码 123456"); ok {
		t.Fatal("发现冲突后，gamma 在列表中的复制按钮应消失")
	}
	app.mu.Lock()
	app.state.SearchQuery = "123456"
	app.mu.Unlock()
	view.Frame()
	if _, ok := view.Find("复制验证码 123456"); ok {
		t.Fatal("切换搜索结果后，冲突邮件 gamma 的列表按钮不得重新出现")
	}
	app.mu.Lock()
	app.state.SearchQuery = ""
	app.state.UnreadOnly = true
	app.mu.Unlock()
	view.Frame()
	if _, ok := view.Find("复制验证码 123456"); ok {
		t.Fatal("切换未读筛选后，冲突邮件 gamma 的列表按钮不得重新出现")
	}

	// 切到邮箱二（同 UID=102）验证身份按完整 MessageKey 隔离。
	app.mu.Lock()
	app.state.SelectAccount("acc-2")
	app.mu.Unlock()
	view.Frame()
	if _, ok := view.Find("复制验证码 123456"); !ok {
		t.Fatal("邮箱二同 UID 邮件不应受邮箱一冲突记录影响")
	}

	// UIDValidity 变化后重新校验应丢弃旧冲突记录。
	app.mu.Lock()
	acc1.Folders[0].UIDValidity = 2
	app.pruneInvalidAccountVerificationCodeStateLocked("acc-1")
	stillConflicted := app.codeConflictKeys[gamma.Key]
	app.mu.Unlock()
	if stillConflicted {
		t.Fatal("文件夹 UIDVALIDITY 变化后应丢弃失效邮件身份的冲突记录")
	}
}

func TestStaleAsyncBodyDoesNotLeakVerificationCodeOrConflict(t *testing.T) {
	now := time.Now()
	slowConflict := &sample.Email{
		Key:              sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 10},
		FromName:         "延迟发件人",
		FromAddr:         "slow@example.com",
		To:               "me@example.com",
		Subject:          "你的登录验证码是 111222",
		PlainText:        "新的验证码是 333444",
		ReceivedAt:       now,
		Unread:           true,
		BodyCached:       false,
		SimulatedDelayMs: 80,
	}
	fastClean := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 11},
		FromName:   "正常发件人",
		FromAddr:   "fast@example.com",
		To:         "me@example.com",
		Subject:    "普通通知",
		PlainText:  "你的验证码是 908070",
		ReceivedAt: now.Add(-time.Minute),
		Unread:     true,
		BodyCached: true,
	}
	acc := &sample.Account{
		ID:          "acc-1",
		DisplayName: "测试",
		Email:       "me@example.com",
		Enabled:     true,
		Folders: []*sample.Folder{
			{Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, Emails: []*sample.Email{slowConflict, fastClean}},
		},
	}
	app, copied, clipMu := makeVerificationTestApp(t, []*sample.Account{acc})

	// 先选延迟冲突邮件，立即切到正常邮件。
	app.selectEmail(slowConflict)
	app.selectEmail(fastClean)

	time.Sleep(140 * time.Millisecond)

	app.mu.Lock()
	rKey, rCode, rOk := app.readerVerificationCodeLocked()
	slowConflicted := app.codeConflictKeys[slowConflict.Key]
	app.mu.Unlock()
	if !rOk || rKey != fastClean.Key || rCode != "908070" {
		t.Fatalf("迟到的旧正文不应污染当前阅读邮件验证码: key=%v code=%q ok=%v", rKey, rCode, rOk)
	}
	if slowConflicted {
		t.Fatal("被丢弃的迟到正文不应写入冲突记录")
	}

	// 验证阅读区整块点击（点击按钮区域）可复制 908070，且切换邮件时立即清掉旧反馈。
	view := mygoui.NewTester(func(c *mygoui.Context) {
		app.view(c)
	}, 1280, 800)
	pillRect, ok := view.Find("复制验证码 908070")
	if !ok {
		t.Fatal("阅读区应显示「复制验证码 908070」按钮")
	}
	// 点击按钮左侧数字区域也能触发整块复制。
	view.ClickAt(pillRect.X+pillRect.W*0.35, pillRect.Y+pillRect.H/2)
	clipMu.Lock()
	gotReaderCopied := append([]string(nil), (*copied)...)
	clipMu.Unlock()
	if len(gotReaderCopied) != 1 || gotReaderCopied[0] != "908070" {
		t.Fatalf("点击阅读区按钮左侧数字区域应复制 908070，实际=%v", gotReaderCopied)
	}
	app.mu.Lock()
	copiedNow := app.isCodeCopiedLocked(codeCopyReader, fastClean.Key)
	app.mu.Unlock()
	if !copiedNow {
		t.Fatal("点击阅读区验证码按钮后应显示已复制反馈")
	}
	if !view.HasText("已复制") {
		t.Fatal("点击阅读区验证码按钮后应显示「已复制」状态")
	}
	app.selectEmail(nil)
	app.mu.Lock()
	cleared := !app.isCodeCopiedLocked(codeCopyReader, fastClean.Key)
	genStatus := app.state.BodyCodeResult.Status
	app.mu.Unlock()
	if !cleared || genStatus != render.VerificationCodeNone {
		t.Fatalf("切换邮件时应立即清除阅读区验证码与复制反馈: cleared=%v status=%v", cleared, genStatus)
	}
}

func TestRealDBCachedBodyAndClearCacheSnippetIsolation(t *testing.T) {
	dir := t.TempDir()
	db, err := store.OpenDB(dir)
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer db.Close()

	secrets := macos.NewMemorySecretStore()
	accRec, _, err := db.AddAccount(store.AccountRecord{
		Provider:    "qq",
		Email:       "tester@qq.com",
		DisplayName: "隔离测试邮箱",
		NetworkMode: netx.ModeDirect,
		Enabled:     true,
		NotifyBadge: true,
	}, "test-pass", secrets)
	if err != nil {
		t.Fatalf("写入测试账户失败: %v", err)
	}
	if err := db.UpsertFolders(accRec.ID, []store.FolderRecord{{
		AccountID:   accRec.ID,
		Name:        "INBOX",
		DisplayName: "收件箱",
		UIDValidity: 7,
		UnreadCount: 2,
		UnreadKnown: true,
	}}); err != nil {
		t.Fatalf("写入测试文件夹失败: %v", err)
	}

	idBody := store.MessageIdentity{AccountID: accRec.ID, FolderName: "INBOX", UIDValidity: 7, UID: 1}
	idSubj := store.MessageIdentity{AccountID: accRec.ID, FolderName: "INBOX", UIDValidity: 7, UID: 2}
	now := time.Now()
	if err := db.UpsertMessageHeaders([]store.MessageRecord{
		{
			Identity:   idBody,
			FromName:   "安全中心",
			FromAddr:   "noreply@example.com",
			ToAddr:     accRec.Email,
			Subject:    "登录验证通知",
			ReceivedAt: now,
			Unread:     true,
		},
		{
			Identity:   idSubj,
			FromName:   "安全中心",
			FromAddr:   "noreply@example.com",
			ToAddr:     accRec.Email,
			Subject:    "你的登录验证码是 019283",
			ReceivedAt: now.Add(-time.Minute),
			Unread:     true,
		},
	}); err != nil {
		t.Fatalf("写入邮件头失败: %v", err)
	}
	if err := db.SaveMessageBody(idBody, "你的验证码是 445566，五分钟内有效。", "", "你的验证码是 445566，五分钟内有效。", nil, nil); err != nil {
		t.Fatalf("写入缓存正文失败: %v", err)
	}

	prefs := store.NewPrefsStore(dir)
	dialer := netx.NewDialer()
	app := NewApp(prefs, db, secrets, dialer)
	app.syncEngine = msync.NewEngine(db, secrets, dialer)
	app.useSampleFallback = false
	app.mu.Lock()
	app.windowActive = true
	app.writeClipboardFn = func(string) error { return nil }
	app.mu.Unlock()
	app.ReloadAccountsFromDB()

	ems := app.state.VisibleEmails()
	if len(ems) != 2 {
		t.Fatalf("预期加载 2 封邮件，实际 %d", len(ems))
	}
	var mBody, mSubj *sample.Email
	for _, em := range ems {
		switch em.Key.UID {
		case 1:
			mBody = em
		case 2:
			mSubj = em
		}
	}
	if mBody == nil || mSubj == nil {
		t.Fatalf("未找到测试邮件: %+v", ems)
	}

	// 1. 列表绝不读取摘要（Snippet），仅主题含码的邮件在列表可复制。
	if _, ok := app.listVerificationCode(mBody, mBody.Key, mBody.Subject); ok {
		t.Fatal("摘要含码但主题无码时，列表不应显示复制按钮")
	}
	if code, ok := app.listVerificationCode(mSubj, mSubj.Key, mSubj.Subject); !ok || code != "019283" {
		t.Fatalf("主题含码邮件应可在列表复制 019283: code=%q ok=%v", code, ok)
	}

	// 2. 离线打开已缓存正文的邮件：通过真实 loadRealBodyAsync -> FetchBody 从 SQLite 命中并识别 445566。
	app.selectEmail(mBody)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		done := !app.state.BodyLoading && app.state.BodyCodeReadyGen == app.state.BodyLoadGen
		app.mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	app.mu.Lock()
	_, rCode, rOk := app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !rOk || rCode != "445566" {
		t.Fatalf("离线打开已缓存邮件应识别出 445566: code=%q ok=%v", rCode, rOk)
	}

	// 3. 清理正文缓存后摘要仍保留，但列表依然不得从摘要出按钮；主题含码邮件仍可从列表复制。
	if err := db.ClearAllBodyCaches(); err != nil {
		t.Fatalf("清理正文缓存失败: %v", err)
	}
	app.ReloadAccountsFromDB()
	if _, ok := app.listVerificationCode(mBody, mBody.Key, mBody.Subject); ok {
		t.Fatal("清理正文缓存后残留摘要不得触发列表复制按钮")
	}
	if code, ok := app.listVerificationCode(mSubj, mSubj.Key, mSubj.Subject); !ok || code != "019283" {
		t.Fatalf("清理正文缓存后主题含码邮件仍应可从列表复制 019283: code=%q ok=%v", code, ok)
	}
}

func TestSingleKeywordMultiCodeHidesBothListAndReaderAndHiddenCompoundHTML(t *testing.T) {
	now := time.Now()
	eMultiList := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 301},
		FromName:   "安全中心",
		FromAddr:   "sec@example.com",
		To:         "me@example.com",
		Subject:    "你的登录验证码是 123456",
		PlainText:  "验证码：123456、789012",
		ReceivedAt: now,
		Unread:     true,
		BodyCached: true,
	}
	eHiddenOnly := &sample.Email{
		Key:              sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 302},
		FromName:         "安全中心",
		FromAddr:         "sec@example.com",
		To:               "me@example.com",
		Subject:          "登录提醒",
		HTML:             `<html><head><style>div.preheader { display: none; }</style></head><body><div class="preheader">验证码：123456</div><p>欢迎登录。</p></body></html>`,
		ReceivedAt:       now.Add(-time.Minute),
		Unread:           true,
		BodyCached:       false,
		SimulatedDelayMs: 10,
	}
	acc := &sample.Account{
		ID:          "acc-1",
		DisplayName: "测试",
		Email:       "me@example.com",
		Enabled:     true,
		Folders: []*sample.Folder{
			{Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, Emails: []*sample.Email{eMultiList, eHiddenOnly}},
		},
	}
	app, _, _ := makeVerificationTestApp(t, []*sample.Account{acc})

	// 1. 打开前列表按主题可复制 123456；打开后因正文同一提示语后含两个不同码，阅读区和列表均应隐藏。
	if code, ok := app.listVerificationCode(eMultiList, eMultiList.Key, eMultiList.Subject); !ok || code != "123456" {
		t.Fatalf("打开前列表应按主题显示 123456: code=%q ok=%v", code, ok)
	}
	app.selectEmail(eMultiList)
	app.mu.Lock()
	_, _, rOk := app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("正文同一提示语后出现两个不同码时，阅读区不应显示按钮")
	}
	if _, ok := app.listVerificationCode(eMultiList, eMultiList.Key, eMultiList.Subject); ok {
		t.Fatal("主题含其中一码但正文同一提示语后含两不同码时，列表按钮也应隐藏")
	}

	// 2. 主题无码 + HTML 含 <style> 隐藏规则且正文单独含码：保持 Uncertain，阅读区不提供复制。
	app.selectEmail(eHiddenOnly)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		app.mu.Lock()
		ready := !app.state.BodyLoading && app.state.BodyHTMLMode
		app.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	app.mu.Lock()
	gen := app.state.BodyLoadGen
	app.mu.Unlock()
	app.finishHTMLLoad(gen, eHiddenOnly.Key, true)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("主题无码且 HTML <style> 含隐藏规则时阅读区不得提供复制")
	}

	// 3. 主题有码 + HTML 含 @media 隐藏样式且正文抽出不同码 -> 返回 Uncertain，不回退主题码，阅读区和列表都隐藏按钮。
	eUncertainMedia := &sample.Email{
		Key:              sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 303},
		FromName:         "安全中心",
		FromAddr:         "sec@example.com",
		To:               "me@example.com",
		Subject:          "你的登录验证码是 123456",
		HTML:             `<html><head><style>@media (max-width: 600px) { .pre { display: none; } }</style></head><body><div class="pre">你的登录验证码是 567890</div></body></html>`,
		ReceivedAt:       now.Add(-2 * time.Minute),
		Unread:           true,
		BodyCached:       false,
		SimulatedDelayMs: 10,
	}
	// 4. 主题有码 + HTML 含 @media 隐藏样式但正文确实无码 -> 仍可安全沿用主题码 123456。
	eMediaNoCode := &sample.Email{
		Key:              sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 304},
		FromName:         "安全中心",
		FromAddr:         "sec@example.com",
		To:               "me@example.com",
		Subject:          "你的登录验证码是 123456",
		HTML:             `<html><head><style>@media (max-width: 600px) { .banner { display: none; } }</style></head><body><div class="banner">欢迎</div><p>请完成验证。</p></body></html>`,
		ReceivedAt:       now.Add(-3 * time.Minute),
		Unread:           true,
		BodyCached:       false,
		SimulatedDelayMs: 10,
	}
	// 5. 主题有码 + 纯文本正文超过 256 KiB -> 不截断判唯一码，也不回退主题码，两处都隐藏按钮。
	eOverLimit := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 305},
		FromName:   "安全中心",
		FromAddr:   "sec@example.com",
		To:         "me@example.com",
		Subject:    "你的登录验证码是 123456",
		PlainText:  "你的登录验证码是 123456\n" + strings.Repeat("x", 260*1024),
		ReceivedAt: now.Add(-4 * time.Minute),
		Unread:     true,
		BodyCached: true,
	}
	acc.Folders[0].Emails = append(acc.Folders[0].Emails, eUncertainMedia, eMediaNoCode, eOverLimit)

	waitHTMLReady := func(em *sample.Email) uint64 {
		app.selectEmail(em)
		dl := time.Now().Add(time.Second)
		for time.Now().Before(dl) {
			app.mu.Lock()
			ready := !app.state.BodyLoading && app.state.BodyHTMLMode
			app.mu.Unlock()
			if ready {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		app.mu.Lock()
		g := app.state.BodyLoadGen
		app.mu.Unlock()
		return g
	}

	gUncertain := waitHTMLReady(eUncertainMedia)
	app.finishHTMLLoad(gUncertain, eUncertainMedia.Key, true)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("正文触发 Uncertain 时阅读区不得回退显示主题码")
	}
	if _, ok := app.listVerificationCode(eUncertainMedia, eUncertainMedia.Key, eUncertainMedia.Subject); ok {
		t.Fatal("正文触发 Uncertain 时列表原主题按钮也应隐藏")
	}

	gNoCode := waitHTMLReady(eMediaNoCode)
	app.finishHTMLLoad(gNoCode, eMediaNoCode.Key, true)
	app.mu.Lock()
	_, rCode, rOk := app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !rOk || rCode != "123456" {
		t.Fatalf("正文确实无码时应沿用主题码 123456: code=%q ok=%v", rCode, rOk)
	}
	if code, ok := app.listVerificationCode(eMediaNoCode, eMediaNoCode.Key, eMediaNoCode.Subject); !ok || code != "123456" {
		t.Fatalf("正文确实无码时列表原主题按钮应保留: code=%q ok=%v", code, ok)
	}

	app.selectEmail(eOverLimit)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("超 256 KiB 正文放弃识别时阅读区不得回退主题码")
	}
	if _, ok := app.listVerificationCode(eOverLimit, eOverLimit.Key, eOverLimit.Subject); ok {
		t.Fatal("超 256 KiB 正文放弃识别时列表原主题按钮也应隐藏")
	}
}

func TestManualMarkUnreadKeepsReaderCopyWithoutRestartingDwell(t *testing.T) {
	now := time.Now()
	plainMail := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 401},
		FromName:   "安全中心",
		FromAddr:   "sec@example.com",
		To:         "me@example.com",
		Subject:    "登录验证通知",
		PlainText:  "你的验证码是 038261，五分钟内有效。",
		ReceivedAt: now,
		Unread:     false,
		BodyCached: true,
	}
	htmlMail := &sample.Email{
		Key:              sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 402},
		FromName:         "安全中心",
		FromAddr:         "sec@example.com",
		To:               "me@example.com",
		Subject:          "HTML 登录通知",
		HTML:             `<html><body><p>你的验证码是 556677</p></body></html>`,
		ReceivedAt:       now.Add(-time.Minute),
		Unread:           false,
		BodyCached:       false,
		SimulatedDelayMs: 10,
	}
	acc := &sample.Account{
		ID:          "acc-1",
		DisplayName: "测试",
		Email:       "me@example.com",
		Enabled:     true,
		Folders: []*sample.Folder{
			{Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, Emails: []*sample.Email{plainMail, htmlMail}},
		},
	}
	app, copied, clipMu := makeVerificationTestApp(t, []*sample.Account{acc})

	// 1. 纯文本邮件：加载完成后手动标回未读，BodyReadyGen 归零防自动已读，但阅读区仍可复制。
	app.selectEmail(plainMail)
	app.triggerToggleRead()
	app.mu.Lock()
	app.maybeRestartDwellOnFocusLocked()
	readyGen := app.state.BodyReadyGen
	codeReadyGen := app.state.BodyCodeReadyGen
	dwellActive := app.dwellTimer != nil
	_, rCode, rOk := app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !plainMail.Unread {
		t.Fatal("手动切换后邮件应为未读")
	}
	if readyGen != 0 || dwellActive {
		t.Fatalf("手动标回未读后不应重启自动已读: readyGen=%d dwellActive=%v", readyGen, dwellActive)
	}
	if codeReadyGen == 0 || !rOk || rCode != "038261" {
		t.Fatalf("手动标回未读后阅读区应仍可复制 038261: codeReadyGen=%d code=%q ok=%v", codeReadyGen, rCode, rOk)
	}
	app.copyVerificationCode(codeCopyReader, plainMail.Key, "")
	clipMu.Lock()
	got1 := append([]string(nil), (*copied)...)
	clipMu.Unlock()
	if len(got1) != 1 || got1[0] != "038261" || !plainMail.Unread {
		t.Fatalf("手动标回未读后点击阅读区复制应成功且保持未读: copied=%v unread=%v", got1, plainMail.Unread)
	}

	// 2. HTML 邮件：finishHTMLLoad(ok=true) 后手动标回未读，同样保持可复制且不重启自动已读。
	app.selectEmail(htmlMail)
	dl := time.Now().Add(time.Second)
	for time.Now().Before(dl) {
		app.mu.Lock()
		ready := !app.state.BodyLoading && app.state.BodyHTMLMode
		app.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	app.mu.Lock()
	gen := app.state.BodyLoadGen
	app.mu.Unlock()
	app.finishHTMLLoad(gen, htmlMail.Key, true)
	app.triggerToggleRead()
	app.mu.Lock()
	app.maybeRestartDwellOnFocusLocked()
	readyGen = app.state.BodyReadyGen
	dwellActive = app.dwellTimer != nil
	_, rCode, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !htmlMail.Unread || readyGen != 0 || dwellActive {
		t.Fatalf("HTML 邮件手动标回未读后应保持未读且不重启自动已读: unread=%v readyGen=%d dwell=%v", htmlMail.Unread, readyGen, dwellActive)
	}
	if !rOk || rCode != "556677" {
		t.Fatalf("HTML 邮件手动标回未读后应仍可复制 556677: code=%q ok=%v", rCode, rOk)
	}
}

func TestConsecutiveCopyDifferentEmailsKeepsOnlyLatestCheckmark(t *testing.T) {
	now := time.Now()
	mailA := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 501},
		FromName:   "服务A",
		FromAddr:   "a@example.com",
		To:         "me@example.com",
		Subject:    "你的登录验证码是 038261",
		ReceivedAt: now,
		Unread:     true,
	}
	mailB := &sample.Email{
		Key:        sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 502},
		FromName:   "服务B",
		FromAddr:   "b@example.com",
		To:         "me@example.com",
		Subject:    "你的登录验证码是 777888",
		ReceivedAt: now.Add(-time.Minute),
		Unread:     true,
	}
	acc := &sample.Account{
		ID:          "acc-1",
		DisplayName: "测试",
		Email:       "me@example.com",
		Enabled:     true,
		Folders: []*sample.Folder{
			{Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, Emails: []*sample.Email{mailA, mailB}},
		},
	}
	app, copied, clipMu := makeVerificationTestApp(t, []*sample.Account{acc})
	app.mu.Lock()
	app.copiedCodeDuration = 120 * time.Millisecond
	app.mu.Unlock()

	codeA, okA := app.listVerificationCode(mailA, mailA.Key, mailA.Subject)
	codeB, okB := app.listVerificationCode(mailB, mailB.Key, mailB.Subject)
	if !okA || !okB || codeA != "038261" || codeB != "777888" {
		t.Fatalf("列表主题识别异常: A=(%q,%v) B=(%q,%v)", codeA, okA, codeB, okB)
	}

	// 先复制 A，65ms 后复制 B：只保留 B 的对勾，A 的旧定时器到期不能清掉 B。
	app.copyVerificationCode(codeCopyList, mailA.Key, codeA)
	time.Sleep(65 * time.Millisecond)
	app.copyVerificationCode(codeCopyList, mailB.Key, codeB)

	app.mu.Lock()
	aCopiedNow := app.isCodeCopiedLocked(codeCopyList, mailA.Key)
	bCopiedNow := app.isCodeCopiedLocked(codeCopyList, mailB.Key)
	app.mu.Unlock()
	if aCopiedNow || !bCopiedNow {
		t.Fatalf("连续复制不同邮件时应只保留最近一次 B 的对勾: A=%v B=%v", aCopiedNow, bCopiedNow)
	}

	time.Sleep(75 * time.Millisecond) // A 的 120ms 定时器已到期，B 尚未到期。
	app.mu.Lock()
	bStillCopied := app.isCodeCopiedLocked(codeCopyList, mailB.Key)
	app.mu.Unlock()
	if !bStillCopied {
		t.Fatal("A 的旧定时器到期不应清掉 B 的新对勾")
	}

	time.Sleep(90 * time.Millisecond)
	app.mu.Lock()
	bExpired := !app.isCodeCopiedLocked(codeCopyList, mailB.Key)
	app.mu.Unlock()
	if !bExpired {
		t.Fatal("B 的定时器到期后应清除对勾")
	}

	clipMu.Lock()
	got := append([]string(nil), (*copied)...)
	clipMu.Unlock()
	if len(got) != 2 || got[0] != "038261" || got[1] != "777888" {
		t.Fatalf("连续复制两封不同邮件结果异常: %v", got)
	}
}

func TestStyleHideAndPromptLineEmailsBeforeAndAfterOpen(t *testing.T) {
	now := time.Now()
	styleHide := `<style>*[class].mb_hide{display:none!important}.d_mb_show{display:none}.d_mb_hide{display:none!important}</style>`
	styleHideSameMail := &sample.Email{
		Key:              sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 601},
		FromName:         "Example Account",
		FromAddr:         "security@example.com",
		To:               "me@example.com",
		Subject:          "Use code 038261 to log in",
		HTML:             `<html><head>` + styleHide + `</head><body><div style="font-size:0px">Hidden preview</div><table><tr><td>Login code</td></tr><tr><td>038261</td></tr></table></body></html>`,
		ReceivedAt:       now,
		Unread:           true,
		BodyCached:       false,
		SimulatedDelayMs: 10,
	}
	promptLineMail := &sample.Email{
		Key:              sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 602},
		FromName:         "示例服务",
		FromAddr:         "login@example.com",
		To:               "me@example.com",
		Subject:          "你的临时登录代码",
		HTML:             `<html><body><p>输入此临时验证码以继续：</p><p><strong>038261</strong></p></body></html>`,
		ReceivedAt:       now.Add(-time.Minute),
		Unread:           true,
		BodyCached:       false,
		SimulatedDelayMs: 10,
	}
	diffCodeMail := &sample.Email{
		Key:              sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 603},
		FromName:         "Example Account",
		FromAddr:         "security@example.com",
		To:               "me@example.com",
		Subject:          "Use code 038261 to log in",
		HTML:             `<html><head>` + styleHide + `</head><body><div style="font-size:0px">Hidden preview</div><table><tr><td>Login code</td></tr><tr><td>567890</td></tr></table></body></html>`,
		ReceivedAt:       now.Add(-2 * time.Minute),
		Unread:           true,
		BodyCached:       false,
		SimulatedDelayMs: 10,
	}
	bodyOnlyUncertainMail := &sample.Email{
		Key:              sample.MessageKey{AccountID: "acc-1", FolderName: "INBOX", UIDValidity: 1, UID: 604},
		FromName:         "Example Account",
		FromAddr:         "security@example.com",
		To:               "me@example.com",
		Subject:          "Login alert",
		HTML:             `<html><head>` + styleHide + `</head><body><div style="font-size:0px">Hidden preview</div><table><tr><td>Login code</td></tr><tr><td>038261</td></tr></table></body></html>`,
		ReceivedAt:       now.Add(-3 * time.Minute),
		Unread:           true,
		BodyCached:       false,
		SimulatedDelayMs: 10,
	}

	acc := &sample.Account{
		ID:          "acc-1",
		DisplayName: "测试",
		Email:       "me@example.com",
		Enabled:     true,
		Folders: []*sample.Folder{
			{Name: "INBOX", DisplayName: "收件箱", UIDValidity: 1, Emails: []*sample.Email{styleHideSameMail, promptLineMail, diffCodeMail, bodyOnlyUncertainMail}},
		},
	}
	app, copied, clipMu := makeVerificationTestApp(t, []*sample.Account{acc})

	openAndFinishHTML := func(em *sample.Email) {
		app.selectEmail(em)
		dl := time.Now().Add(time.Second)
		for time.Now().Before(dl) {
			app.mu.Lock()
			ready := !app.state.BodyLoading && app.state.BodyHTMLMode
			app.mu.Unlock()
			if ready {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		app.mu.Lock()
		g := app.state.BodyLoadGen
		app.mu.Unlock()
		app.finishHTMLLoad(g, em.Key, true)
	}

	// 1. 样式表含隐藏声明但主题与正文同码：打开前列表可复制 038261；打开后列表与阅读区均保留可复制 038261。
	if code, ok := app.listVerificationCode(styleHideSameMail, styleHideSameMail.Key, styleHideSameMail.Subject); !ok || code != "038261" {
		t.Fatalf("同码样式隐藏邮件打开前列表应可复制 038261: code=%q ok=%v", code, ok)
	}
	openAndFinishHTML(styleHideSameMail)
	if code, ok := app.listVerificationCode(styleHideSameMail, styleHideSameMail.Key, styleHideSameMail.Subject); !ok || code != "038261" {
		t.Fatalf("同码样式隐藏邮件打开后列表应保持可复制 038261: code=%q ok=%v", code, ok)
	}
	app.mu.Lock()
	_, rCode, rOk := app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !rOk || rCode != "038261" {
		t.Fatalf("同码样式隐藏邮件打开后阅读区应可复制 038261: code=%q ok=%v", rCode, rOk)
	}
	app.copyVerificationCode(codeCopyReader, styleHideSameMail.Key, "")

	// 2. 主题无码 + 正文提示行下一段独立六位纯数字：打开前列表无按钮，打开后阅读区可复制 038261。
	if _, ok := app.listVerificationCode(promptLineMail, promptLineMail.Key, promptLineMail.Subject); ok {
		t.Fatal("主题无码时列表不应显示复制按钮")
	}
	openAndFinishHTML(promptLineMail)
	if _, ok := app.listVerificationCode(promptLineMail, promptLineMail.Key, promptLineMail.Subject); ok {
		t.Fatal("主题无码邮件打开后列表仍不应显示复制按钮")
	}
	app.mu.Lock()
	_, rCode, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if !rOk || rCode != "038261" {
		t.Fatalf("提示行独立数字邮件打开后阅读区应可复制 038261: code=%q ok=%v", rCode, rOk)
	}
	app.copyVerificationCode(codeCopyReader, promptLineMail.Key, "")

	clipMu.Lock()
	got := append([]string(nil), (*copied)...)
	clipMu.Unlock()
	if len(got) != 2 || got[0] != "038261" || got[1] != "038261" {
		t.Fatalf("两类样例阅读区复制应完整保留前导零 038261: %v", got)
	}

	// 3. 负例：主题与正文不同码 -> 打开后两处均隐藏。
	openAndFinishHTML(diffCodeMail)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("样式表含隐藏声明且主题与正文不同码时，阅读区不得显示按钮")
	}
	if _, ok := app.listVerificationCode(diffCodeMail, diffCodeMail.Key, diffCodeMail.Subject); ok {
		t.Fatal("样式表含隐藏声明且主题与正文不同码时，列表按钮应隐藏")
	}

	// 4. 负例：主题无码且正文单独含码 + 样式表含隐藏声明 -> 阅读区不显示按钮。
	openAndFinishHTML(bodyOnlyUncertainMail)
	app.mu.Lock()
	_, _, rOk = app.readerVerificationCodeLocked()
	app.mu.Unlock()
	if rOk {
		t.Fatal("正文单独含码且可见性不确定时，阅读区不得显示按钮")
	}
}
