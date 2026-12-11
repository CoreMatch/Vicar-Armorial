package community

import "strings"

var messages = map[string][2]string{
	"panelTitle":               {"Vicar 操作面板", "Vicar command menu"},
	"chooseButton":             {"点选下方按钮。", "Choose a button below."},
	"manualCommand":            {"请手动 @机器人并输入 {command}", "Mention the bot and type {command}"},
	"mcStatus":                 {"MC 状态", "MC status"},
	"haStatus":                 {"HA 状态", "HA status"},
	"confirmLabel":             {"提交口令", "Submit code"},
	"bindLabel":                {"绑定账号", "Link account"},
	"skinLabel":                {"旋转皮肤", "Skin preview"},
	"shoutLabel":               {"游戏喊话", "Shout in Minecraft"},
	"whisperLabel":             {"游戏私聊", "Whisper in Minecraft"},
	"webPanel":                 {"网页面板", "Web panel"},
	"codeArgument":             {"8位绑定口令", "8-digit code"},
	"textArgument":             {"内容", "message"},
	"playerArgument":           {"玩家名", "player name"},
	"pendingHint":              {"打开刚收到的链接，在网页生成 8 位口令后提交。可发送 /vicar 绑定 重新获取链接。", "Open the link you received and submit the 8-digit code shown on the page. Send /vicar bind for a new link."},
	"boundSkinHint":            {"完成绑定后可预览皮肤。", "Link your account to preview your skin."},
	"boundChatHint":            {"完成绑定后可预览皮肤、喊话和私聊。", "Link your account to preview skins, shout, and whisper."},
	"chatHint":                 {"喊话填写内容。私聊填写玩家名，正文在网页发送。", "For a shout, enter your message. For a whisper, enter a player name and write the message on the web page."},
	"relayHint":                {"Minecraft 内发送 /vicar qq 内容可向本群喊话。", "In Minecraft, use /vicar qq <message> to send a message to this group."},
	"bindFirst":                {"请先发送 /vicar 绑定。", "Link your Armorial account with /vicar bind first."},
	"chatDisabled":             {"本群未开启 Minecraft 互喊。", "The Minecraft chat relay is disabled in this group."},
	"bindingDisabled":          {"本群尚未配置 Armorial 绑定。", "Armorial account linking is unavailable in this group."},
	"confirmUsage":             {"请发送 /vicar 确认 加上网页显示的 8 位口令。", "Send /vicar confirm followed by the 8-digit code shown on the web page."},
	"helpUsage":                {"请发送 /vicar 帮助 查看用法。", "Send /vicar help to see the available commands."},
	"alreadyBound":             {"当前 QQ 已绑定 Armorial。发送 /vicar 皮肤 可预览默认角色。", "This QQ account is already linked to Armorial. Send /vicar skin to preview your default character."},
	"bindingLink":              {"打开链接登录 Armorial，生成 8 位绑定口令。请在 10 分钟内回到本群 @Vicar 并发出口令，也可发送网页上的绑定指令：\n{link}", "Open the link, sign in to Armorial, and generate an 8-digit code. Within 10 minutes, return to this group and mention @Vicar with the code or send the command shown on the page.\n{link}"},
	"invalidCodeLinked":        {"口令无效或已过期。当前 QQ 已绑定 Armorial。", "The code is invalid or expired. This QQ account is already linked to Armorial."},
	"invalidCode":              {"口令无效或已过期。请发送 /vicar 绑定 重新开始。", "The code is invalid or expired. Send /vicar bind to start again."},
	"unlinkFirst":              {"请先在 Vicar 网页面板解除绑定，再绑定其他 Armorial 账号。", "Unlink your QQ account in the Vicar web panel before linking a different Armorial account."},
	"accountTaken":             {"该 Armorial 账号已绑定其他 QQ，请先在 Vicar 网页面板解除绑定。", "This Armorial account is linked to another QQ account. Unlink it in the Vicar web panel first."},
	"bindingComplete":          {"Armorial 绑定完成。发送 /vicar 皮肤 查看旋转预览。", "Armorial account linked. Send /vicar skin for a rotating skin preview."},
	"bindingCompleteNoProfile": {"Armorial 绑定完成。创建 Minecraft 角色后即可预览皮肤。", "Armorial account linked. Create a Minecraft character to preview its skin."},
	"unlinked":                 {"已解除本 QQ 的 Armorial 绑定。", "This QQ account has been unlinked from Armorial."},
	"defaultProfileFailed":     {"暂时无法查询 Armorial 的默认 Minecraft 角色，请稍后重试。", "Could not look up your default Minecraft character in Armorial. Try again shortly."},
	"noDefaultProfile":         {"当前 Armorial 账号没有默认 Minecraft 角色。请先在 Armorial 创建角色。", "Your Armorial account has no default Minecraft character. Create a character in Armorial first."},
	"profileNotFound":          {"找不到 Minecraft 角色。请检查 Armorial 当前的默认角色后重试。", "Minecraft character not found. Check your default character in Armorial and try again."},
	"skinProfileFailed":        {"暂时无法读取 Minecraft 角色的皮肤资料，请稍后重试。", "Could not load this Minecraft character’s skin information. Try again shortly."},
	"noSkin":                   {"你的默认 Minecraft 角色还没有设置皮肤。请先在 Armorial 设置皮肤，再发送 /vicar 皮肤。", "Your default Minecraft character has no skin set. Set a skin in Armorial, then send /vicar skin."},
	"invalidSkinURL":           {"当前皮肤的材质地址无法用于预览。请在 Armorial 重新设置皮肤后再试。", "This skin’s texture URL cannot be used for a preview. Set the skin again in Armorial and retry."},
	"missingSkin":              {"当前皮肤的材质文件已找不到。请在 Armorial 重新设置皮肤后再试。", "The current skin’s texture file could not be found. Set the skin again in Armorial and retry."},
	"previewFailed":            {"暂时无法生成旋转皮肤预览，请稍后重试。", "Could not generate a rotating skin preview. Try again shortly."},
	"previewLink":              {"旋转皮肤 GIF：{link}", "Rotating skin GIF: {link}"},
	"commandFailed":            {"暂时无法完成这条指令，请稍后再试。", "Could not complete this command. Try again shortly."},
	"shoutUsage":               {"用法：/vicar 喊话 内容（最多 200 字）", "Usage: /vicar shout <message> (up to 200 characters)"},
	"whisperUsage":             {"用法：/vicar 私聊 玩家名。请在打开的网页里输入私聊内容。", "Usage: /vicar whisper <player name>. Enter your message on the web page."},
	"chatOffline":              {"Minecraft 聊天暂未连接，请稍后再试。", "The Minecraft chat relay is offline. Try again shortly."},
	"chatBusy":                 {"消息太多，请稍后再试。", "The message queue is full. Try again shortly."},
	"shoutQueued":              {"已排队发送到 Minecraft。", "Your message is queued for Minecraft."},
	"playerOffline":            {"该玩家当前不在线，请核对玩家名。", "That player is offline. Check the player name."},
	"whisperLink":              {"请使用已绑定的 Armorial 账号打开链接，在网页输入私聊内容（5 分钟有效）：\n{link}", "Open the link with your linked Armorial account to write your whisper. The link expires in 5 minutes.\n{link}"},
	"statusUnavailable":        {"暂时无法取得服务状态，请稍后查询。", "Service status is temporarily unavailable. Try again shortly."},
}

func localized(locale, key string) string {
	if locale == "en" {
		return messages[key][1]
	}
	return messages[key][0]
}
func with(locale, key, name, value string) string {
	return strings.ReplaceAll(localized(locale, key), "{"+name+"}", value)
}
