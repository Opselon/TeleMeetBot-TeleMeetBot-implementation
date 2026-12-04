package bot

import (
	"fmt"
	"time"
)

// liveCommand mints a live-view link (/live): the operator opens it to
// watch the session's real Meet tab live and press its buttons himself.
// The link is minted even when no session is running yet — the page waits
// and follows the session once it starts.
func (b *Bot) liveCommand(chatID, userID int64) {
	if b.liveLink == nil {
		b.sendText(chatID, "🔴 Live view is unavailable on this installation.", mainMenuKB())
		return
	}
	link, expires, err := b.liveLink(userID)
	if err != nil && link == "" {
		b.sendText(chatID, "❌ "+esc(err.Error()), mainMenuKB())
		return
	}
	mins := int(time.Until(expires).Minutes())
	if mins < 1 {
		mins = 1
	}
	b.sendText(chatID, fmt.Sprintf(`🔴 <b>مشاهده زنده — Live view</b>

<a href="%s">باز کردن صفحه زنده</a>

این لینک تبِ Meet سشن را <b>زنده</b> نشان می‌دهد — همان صفحه‌ی واقعی که ربات می‌بیند. روی تصویر کلیک کنید تا دکمه‌ها را خودتان بزنید (Join now / Ask to join / Continue as guest). اگر صفحه‌ی ورود گوگل آمد، روی فیلد کلیک کنید و با جعبه‌ی تایپ، ایمیل/رمز را وارد کنید.

• اعتبار: حدود %d دقیقه — با پایان سشن لینک می‌میرد.
• اگر هنوز سشنی شروع نشده، صفحه صبر می‌کند و به‌محض شروع سشن، دنبالش می‌کند.
• فقط تبِ Meet: کلیک و تایپ شما به تبِ مدیا نمی‌رسد.`, esc(link), mins), mainMenuKB())
}
