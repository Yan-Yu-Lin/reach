# Reach Windows 註冊前安全測試 — 2026-12-18

基準：Stage 5 `79a076a`，本機 `fix/windows-keyfile-safety`。修復候選，**不是開放註冊的核准**。未變更 release 目標、`setup.ps1` 或 hub 註冊政策；未查詢正式服務。

## 變更與相容性

- `authorized_keys` 改從本機固定磁碟根目錄逐層開啟並保留目錄 handle，不允許刪除共享。拒絕 reparse point、多重硬連結、資料流、非預期檔名、UNC 和模稜兩可的路徑。讀取、內建 SSH 讀取與寫入共用這套路徑規則。
- 暫存檔建立時就指定不繼承的 DACL，寫入前讀回核對。共用管理員檔只允許 SYSTEM、Administrators；個人檔另允許指定使用者。無法驗證權限時不再盡力寫入。替換與失敗清理用 handle，替換後驗證最終路徑；若最後一步失敗，檔案可能已替換，並不自動還原。
- 網路磁碟、透過 junction 的使用者目錄、短檔名別名及自訂檔名需注意相容性。

## 測試結果

使用現有 Go 1.26.1 與離線快取，Windows ARM64、AMD64 的 `go test -c ./cmd/reach-agent` 通過。執行環境為無網卡的 Windows 11 ARM64 Parallels 副本 `ReachOffline.oAitaMeo`，關閉雙向資料夾、剪貼簿與應用分享。為使用既有 Tools 的 `prlctl exec`，副本的整體隔離開關關閉；測試程式由唯讀 ISO 提供。只用臨時目錄與測試資料，無正式憑證或外部 SSH。

| 項目 | 結果 |
|---|---|
| Windows `TestWindowsKey*` | SYSTEM 下通過個人與管理員檔建立、替換及 DACL；父目錄改名遭拒；junction、硬連結遭拒；鎖檔失敗保留原內容且無暫存殘留。登入使用者亦通過個人檔、明確帳戶 SID、路徑保護與失敗處理。 |
| Windows 呼叫端 | `TestSyncKeys*` 兩身分均通過；SYSTEM 下 `TestInstallAdminKeysBareForInternalSSHD`、`TestWindowsSSHDScriptPolicy` 通過。 |
| PowerShell | 原則為 Restricted，未更動；直接執行 `scripts/test-setup-ps1-policy.ps1` 被擋，不能算整份通過。另用解析器擷取 `Test-ReachOpenSSHPolicy` 函式，實際 sshd（Running / Automatic）唯讀檢查通過、前後狀態相同。缺少服務、Manual、Disabled、Auto 四種狀態搭配是否 opt-in 的八個模擬判斷均通過，未執行安裝器。 |
| Mac 定向 `go test` | `TestWindowsRegistrationRefusedUnlessEnabled` 在隔離測試 server 通過（預設 403、不留請求、測試物件明確允許才接受）。路徑、DACL、sshd 政策、同步、內建 SSH 金鑰安裝、Unix symlink 與超限檔回歸通過。 |

## 正式開放前仍需確認

未跑原設計的 10,000 次並行 junction 交換壓測；這輪使用確定性的父目錄改名拒絕及靜態 junction 測試，不能等同壓測。尚無 x64 Windows 實機結果，未驗證完整 PowerShell 安裝、重裝、移除、跨帳戶 SYSTEM 代寫、停用或未安裝 sshd 的真實主機、簽章發布、端到端註冊與 SSH 登入。需另行審查，不應僅憑本報告開放正式註冊。
