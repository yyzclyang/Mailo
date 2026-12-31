package ui

import (
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"
	"mailo/internal/render"
	"mailo/internal/sample"
)

type codeCopyLocation uint8

const (
	codeCopyList codeCopyLocation = iota + 1
	codeCopyReader
)

type codeFeedbackTarget struct {
	loc codeCopyLocation
	key sample.MessageKey
}

// computeEmailBodyVerificationCode 在锁外合并主题与实际展示正文中的验证码，避免扫描正文占用界面锁。
func computeEmailBodyVerificationCode(subject string, htmlMode bool, rawHTML, plainText string) (render.VerificationCodeResult, bool) {
	subjRes := render.ExtractVerificationCodeFromSubject(subject)
	var bodyRes render.VerificationCodeResult
	if htmlMode {
		bodyRes = render.ExtractVerificationCodeFromHTML(rawHTML)
	} else {
		bodyRes = render.ExtractVerificationCodeFromText(plainText)
	}
	return render.MergeVerificationCode(subjRes, bodyRes)
}

// listVerificationCode 仅依据邮件完整主题与内存冲突记录决定列表行是否可复制；结果随邮件对象缓存。
func (a *PrototypeApp) listVerificationCode(em *sample.Email, key sample.MessageKey, subject string) (string, bool) {
	a.mu.Lock()
	if a.codeConflictKeys[key] {
		a.mu.Unlock()
		return "", false
	}
	if em != nil && em.SubjCodeParsed && em.SubjCodeSource == subject {
		code := em.SubjCode
		a.mu.Unlock()
		return code, code != ""
	}
	a.mu.Unlock()

	res := render.ExtractVerificationCodeFromSubject(subject)
	code := ""
	if res.Status == render.VerificationCodeUnique {
		code = res.Code
	}

	a.mu.Lock()
	if em != nil {
		em.SubjCodeSource = subject
		em.SubjCode = code
		em.SubjCodeParsed = true
	}
	conflict := a.codeConflictKeys[key]
	a.mu.Unlock()
	if conflict {
		return "", false
	}
	return code, code != ""
}

// readerVerificationCodeLocked 仅依赖独立的 BodyCodeReadyGen，不与自动已读用的 BodyReadyGen 耦合，
// 确保手动标回未读后仍可复制且不会重新触发自动已读。
func (a *PrototypeApp) readerVerificationCodeLocked() (sample.MessageKey, string, bool) {
	m := a.state.SelectedEmail()
	if m == nil || a.state.BodyLoading {
		return sample.MessageKey{}, "", false
	}
	gen := a.state.BodyLoadGen
	if gen == 0 || a.state.BodyCodeReadyGen != gen {
		return sample.MessageKey{}, "", false
	}
	if a.state.BodyCodeResult.Status != render.VerificationCodeUnique || a.state.BodyCodeResult.Code == "" {
		return sample.MessageKey{}, "", false
	}
	return m.Key, a.state.BodyCodeResult.Code, true
}

func (a *PrototypeApp) markVerificationCodeConflictLocked(key sample.MessageKey) {
	if key.AccountID == "" {
		return
	}
	if a.codeConflictKeys == nil {
		a.codeConflictKeys = make(map[sample.MessageKey]bool)
	}
	a.codeConflictKeys[key] = true
	if a.copiedCodeTarget.key == key {
		a.copiedCodeTarget = codeFeedbackTarget{}
	}
}

func (a *PrototypeApp) isCodeCopiedLocked(loc codeCopyLocation, key sample.MessageKey) bool {
	return a.copiedCodeTarget.loc == loc && a.copiedCodeTarget.key == key
}

func (a *PrototypeApp) clearReaderCodeFeedbackLocked() {
	if a.copiedCodeTarget.loc == codeCopyReader {
		a.copiedCodeTarget = codeFeedbackTarget{}
	}
}

func (a *PrototypeApp) clearVerificationCodeKeysLocked(keys []sample.MessageKey) {
	for _, k := range keys {
		delete(a.codeConflictKeys, k)
		if a.copiedCodeTarget.key == k {
			a.copiedCodeTarget = codeFeedbackTarget{}
		}
	}
}

func (a *PrototypeApp) clearAccountVerificationCodeStateLocked(accountID string) {
	for k := range a.codeConflictKeys {
		if k.AccountID == accountID {
			delete(a.codeConflictKeys, k)
		}
	}
	if a.copiedCodeTarget.key.AccountID == accountID {
		a.copiedCodeTarget = codeFeedbackTarget{}
	}
}

// pruneInvalidAccountVerificationCodeStateLocked 在文件夹重载后清理已删除文件夹或 UIDVALIDITY 变化的旧冲突记录。
func (a *PrototypeApp) pruneInvalidAccountVerificationCodeStateLocked(accountID string) {
	var acc *sample.Account
	for _, item := range a.state.Accounts {
		if item != nil && item.ID == accountID {
			acc = item
			break
		}
	}
	if acc == nil {
		a.clearAccountVerificationCodeStateLocked(accountID)
		return
	}
	folderUIDVal := make(map[string]uint32, len(acc.Folders))
	for _, f := range acc.Folders {
		if f != nil {
			folderUIDVal[f.Name] = f.UIDValidity
		}
	}
	invalid := func(k sample.MessageKey) bool {
		if k.AccountID != accountID {
			return false
		}
		uv, ok := folderUIDVal[k.FolderName]
		return !ok || (uv > 0 && k.UIDValidity > 0 && uv != k.UIDValidity)
	}
	for k := range a.codeConflictKeys {
		if invalid(k) {
			delete(a.codeConflictKeys, k)
		}
	}
	if a.copiedCodeTarget.loc != 0 && invalid(a.copiedCodeTarget.key) {
		a.copiedCodeTarget = codeFeedbackTarget{}
	}
}

func (a *PrototypeApp) clearAllVerificationCodeStateLocked() {
	a.codeConflictKeys = nil
	a.copiedCodeTarget = codeFeedbackTarget{}
}

func (a *PrototypeApp) copiedFeedbackDelay() time.Duration {
	if a.copiedCodeDuration > 0 {
		return a.copiedCodeDuration
	}
	return 1500 * time.Millisecond
}

// copyVerificationCode 在点击时核对目标邮件身份与冲突状态，释放界面锁后写入剪贴板，并仅保留最近一次复制的对勾。
func (a *PrototypeApp) copyVerificationCode(loc codeCopyLocation, key sample.MessageKey, listCode string) {
	var (
		code    string
		writeFn func(string) error
	)

	a.mu.Lock()
	writeFn = a.writeClipboardFn
	switch loc {
	case codeCopyReader:
		rKey, rCode, ok := a.readerVerificationCodeLocked()
		if !ok || rKey != key {
			a.mu.Unlock()
			return
		}
		code = rCode
	case codeCopyList:
		if a.codeConflictKeys[key] || listCode == "" {
			a.mu.Unlock()
			return
		}
		code = listCode
	default:
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()

	var err error
	if writeFn != nil {
		err = writeFn(code)
	} else {
		err = mygo.Clipboard.Write(transfer.TextData(code))
	}
	if err != nil {
		a.setToast("复制失败，请重试")
		return
	}

	target := codeFeedbackTarget{loc: loc, key: key}
	a.mu.Lock()
	if a.quitting {
		a.mu.Unlock()
		return
	}
	a.copiedCodeSeq++
	seq := a.copiedCodeSeq
	a.copiedCodeTarget = target
	delay := a.copiedFeedbackDelay()
	a.mu.Unlock()
	a.invalidate()

	time.AfterFunc(delay, func() {
		a.mu.Lock()
		changed := false
		if a.copiedCodeSeq == seq && a.copiedCodeTarget == target {
			a.copiedCodeTarget = codeFeedbackTarget{}
			changed = true
		}
		quitting := a.quitting
		a.mu.Unlock()
		if changed && !quitting {
			a.invalidate()
		}
	})
}
