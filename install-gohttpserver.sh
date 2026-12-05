#!/bin/bash

# @Author      ：幸运锦鲤
# @Time        : 2026-07-20 23:55:44
# @version     : bash
# @Update time : 2026-11-08
# @Description : gohttpserver 一键安装脚本


# Color definitions for terminal output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
NC='\033[0m' # No Color

# Logging functions
log_info() {
    echo -e "$1"
}

log_success() {
    echo -e "${GREEN}$1${NC}"
}

log_error() {
    echo -e "${RED}$1${NC}"
}

log_step() {
    echo -e "${YELLOW}$1${NC}"
}

log_warn() {
    echo -e "${YELLOW}$1${NC}"
}

# is_elf_binary <path>: 校验文件以 ELF 魔数（\x7fELF）开头。
# 不依赖 file 命令（精简系统常未预装），od 属 coreutils/busybox 均可用。
is_elf_binary() {
    [ "$(head -c 4 "$1" | od -An -tx1 | tr -d ' \n')" = "7f454c46" ]
}


# Global variables
INSTALL_DIR="/opt/gohttpserver"
DATA_DIR="/opt/gohttpserver/data"
SERVICE_NAME="gohttpserver"
BINARY_PATH="$INSTALL_DIR/gohttpserver"
DB_FILE="$INSTALL_DIR/gohttpserver.db"
DEFAULT_PORT="8000"
LISTEN_PORT=""
REPO="toluckykoi/gohttpserver"
# 镜像源: github 或 gitee（根据网络环境自动检测）
MIRROR="github"
# TUI 工具: whiptail / dialog / 空（回退纯文本）
TUI_TOOL=""

# 功能选项
ENABLE_UPLOAD=false
ENABLE_DELETE=false
ENABLE_EDIT=false
ENABLE_LOGIN=false
ROOT_DIR=""

# ==========================================================
# TUI / 交互层
# ==========================================================

# 检测可用的 TUI 工具
detect_tui() {
    if command -v whiptail >/dev/null 2>&1; then
        TUI_TOOL="whiptail"
    elif command -v dialog >/dev/null 2>&1; then
        TUI_TOOL="dialog"
    else
        TUI_TOOL=""
    fi
}

# 是否启用 TUI
tui_enabled() {
    [ -n "$TUI_TOOL" ]
}

# 菜单选择
# 用法: ui_menu "标题" "提示" tag1 "item1" tag2 "item2" ...
# 返回: 选中的 tag（输出到 stdout），取消返回非零
ui_menu() {
    local title="$1"; shift
    local prompt="$1"; shift

    if tui_enabled; then
        $TUI_TOOL --title "$title" --menu "$prompt" 20 70 10 "$@" 3>&1 1>&2 2>&3
        return $?
    fi

    # 纯文本回退
    {
        echo
        echo "=============================================================="
        echo "  $title"
        echo "=============================================================="
        echo "$prompt"
        echo
        local tag item
        local args=("$@")
        local i=0
        while [ $i -lt ${#args[@]} ]; do
            tag="${args[$i]}"
            item="${args[$((i + 1))]}"
            echo "  $tag) $item"
            i=$((i + 2))
        done
        echo
    } >&2
    local choice
    read -r -p "输入选项: " choice >&2
    echo "$choice"
}

# 输入框
# 用法: ui_input "标题" "提示" "默认值"
# 返回: 输入内容（输出到 stdout），取消返回非零
ui_input() {
    local title="$1"
    local prompt="$2"
    local default="$3"

    if tui_enabled; then
        $TUI_TOOL --title "$title" --inputbox "$prompt" 12 70 "$default" 3>&1 1>&2 2>&3
        return $?
    fi

    local input
    read -r -p "$prompt [默认: $default]: " input >&2
    if [ -z "$input" ]; then
        echo "$default"
    else
        echo "$input"
    fi
}

# 是/否确认
# 用法: ui_yesno "标题" "提示"
# 返回: 0 表示 是，1 表示 否
ui_yesno() {
    local title="$1"
    local prompt="$2"

    if tui_enabled; then
        $TUI_TOOL --title "$title" --yesno "$prompt" 12 70
        return $?
    fi

    local confirm
    read -r -p "$prompt (Y/n): " confirm >&2
    if [[ $confirm =~ ^[Nn]$ ]]; then
        return 1
    fi
    return 0
}

# 信息提示框
# 用法: ui_msgbox "标题" "内容"
ui_msgbox() {
    local title="$1"
    local content="$2"

    if tui_enabled; then
        $TUI_TOOL --title "$title" --msgbox "$content" 20 72
        return
    fi

    echo
    echo "=============================================================="
    echo "  $title"
    echo "=============================================================="
    echo -e "$content"
    echo "=============================================================="
    read -r -p "按回车键继续..." _
}

# 显示横幅（仅纯文本模式）
show_banner() {
    if tui_enabled; then
        return
    fi
    clear
    local mirror_display="GitHub"
    [ "$MIRROR" = "gitee" ] && mirror_display="Gitee"
    echo "=============================================================="
    echo "         GoHTTPServer Installer"
    echo "    https://github.com/toluckykoi/gohttpserver"
    echo "    下载源: ${mirror_display}"
    echo "=============================================================="
    echo
}

# ==========================================================
# 基础检查
# ==========================================================

# 检测网络环境，自动选择镜像源
detect_mirror() {
    log_step "检测网络环境..."

    # 方法1: 检测时区（中国标准时间）
    local timezone=$(timedatectl 2>/dev/null | grep "Time zone" | awk '{print $3}')
    if [[ "$timezone" == *"Shanghai"* ]] || [[ "$timezone" == *"Chongqing"* ]] || [[ "$timezone" == *"Asia"* && "$timezone" == *"China"* ]]; then
        MIRROR="gitee"
        log_info "检测到中国时区: $timezone，使用 Gitee 镜像"
        return
    fi

    # 方法2: 尝试访问 GitHub，如果超时则使用 Gitee
    if command -v curl >/dev/null 2>&1; then
        if ! curl -s --connect-timeout 5 --max-time 10 https://github.com >/dev/null 2>&1; then
            MIRROR="gitee"
            log_info "无法访问 GitHub，使用 Gitee 镜像"
            return
        fi
    fi

    # 方法3: 检测系统语言环境
    local lang=${LANG:-""}
    if [[ "$lang" == *"zh_CN"* ]]; then
        MIRROR="gitee"
        log_info "检测到中文语言环境，使用 Gitee 镜像"
        return
    fi

    MIRROR="github"
    log_info "使用 GitHub 镜像"
}

# Check if running as root
check_root() {
    if [ "$EUID" -ne 0 ]; then
        log_error "请使用 root 权限运行此脚本"
        exit 1
    fi
}

# Check for systemd
check_systemd() {
    if ! command -v systemctl >/dev/null 2>&1; then
        return 1
    else
        return 0
    fi
}

# Detect system architecture
# 返回产物文件名中的架构标识（与 build.sh 的产物命名一致）
detect_arch() {
    local arch=$(uname -m)
    case $arch in
        x86_64)
            echo "x64"
            ;;
        aarch64)
            echo "arm64"
            ;;
        *)
            log_error "不支持的架构: $arch (仅提供 x64 / arm64 产物)"
            exit 1
            ;;
    esac
}

# Check if GoHTTPServer is already installed
is_installed() {
    if [ -f "$BINARY_PATH" ]; then
        return 0 # 0 means true in bash exit codes
    else
        return 1 # 1 means false
    fi
}

# Install dependencies
install_dependencies() {
    log_step "检查并安装依赖..."

    if ! command -v curl >/dev/null 2>&1; then
        if command -v apt >/dev/null 2>&1; then
            log_info "使用 apt 安装依赖..."
            apt update
            apt install -y curl
        elif command -v yum >/dev/null 2>&1; then
            log_info "使用 yum 安装依赖..."
            yum install -y curl
        elif command -v apk >/dev/null 2>&1; then
            log_info "使用 apk 安装依赖..."
            apk add curl
        else
            log_error "未找到支持的包管理器 (apt/yum/apk)"
            exit 1
        fi
    fi
}

# 将 git tag 转换为产物文件名中的版本号（与 build.sh 的产物命名规则一致）:
#   v1.2.0 -> 1.2.0
# 规则：去掉首尾空白和 v 前缀，非法字符统一替换为 -
version_from_tag() {
    echo "$1" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e 's/^[vV]//' -e 's#[^0-9A-Za-z._-]#-#g'
}

# Get download URL based on mirror
get_download_url() {
    local arch=$1 # x64 / arm64
    local api_base dl_base

    if [ "$MIRROR" = "gitee" ]; then
        api_base="https://gitee.com/api/v5/repos/${REPO}/releases"
        dl_base="https://gitee.com/${REPO}/releases/download"
    else
        api_base="https://api.github.com/repos/${REPO}/releases"
        dl_base="https://github.com/${REPO}/releases/download"
    fi

    local tag
    log_info "从 ${MIRROR} 获取最新稳定版本..." >&2
    tag=$(curl -s "${api_base}/latest" | grep '"tag_name"' | head -1 | sed -e 's/.*"tag_name": *"//' -e 's/".*//')

    if [ -z "$tag" ]; then
        log_error "未找到稳定版本" >&2
        return 1
    fi

    log_info "最新版本: $tag" >&2
    local ver
    ver=$(version_from_tag "$tag")
    # 产物名: gohttpserver-<版本号>-<系统>-<架构>
    echo "${dl_base}/${tag}/gohttpserver-${ver}-linux-${arch}"
}

# ==========================================================
# 业务操作
# ==========================================================

# 选择功能选项
select_features() {
    # 先询问是否启用登录认证
    if ui_yesno "启用登录" "是否启用用户名密码登录？\n\n启用后将自动开启上传/删除/编辑功能。\n默认账号: admin\n默认密码: admin\n\n建议首次登录后修改密码。"; then
        ENABLE_LOGIN=true
        # --login 会自动启用 upload/delete/edit，无需再单独询问
        ENABLE_UPLOAD=true
        ENABLE_DELETE=true
        ENABLE_EDIT=true
        log_info "已启用登录，自动开启上传/删除/编辑功能"
    else
        # 未启用登录时，分别询问各功能
        if ui_yesno "启用上传" "是否启用文件上传功能？"; then
            ENABLE_UPLOAD=true
        fi

        if ui_yesno "启用删除" "是否启用文件删除功能？"; then
            ENABLE_DELETE=true
        fi

        if ui_yesno "启用编辑" "是否启用文件编辑功能？"; then
            ENABLE_EDIT=true
        fi
    fi

    # 数据文件夹路径
    ROOT_DIR=$(ui_input "数据文件夹" "请输入数据文件夹路径（服务器上将对外提供的目录）：" "$DATA_DIR")
    if [ $? -ne 0 ] || [ -z "$ROOT_DIR" ]; then
        ROOT_DIR="$DATA_DIR"
    fi

    # 创建目录
    mkdir -p "$ROOT_DIR"
    log_info "数据文件夹: $ROOT_DIR"
}

# Binary installation
install_binary() {
    log_step "开始二进制安装..."

    if is_installed; then
        ui_msgbox "提示" "GoHTTPServer 已安装。\n如需升级，请使用主菜单中的升级选项。"
        return
    fi

    # 监听端口输入，校验范围 1-65535
    while true; do
        local input_port
        input_port=$(ui_input "监听端口" "请输入 GoHTTPServer 的监听端口 (1-65535)：" "$DEFAULT_PORT")
        # 取消输入
        if [ $? -ne 0 ]; then
            log_info "安装已取消"
            return
        fi
        if [[ -z "$input_port" ]]; then
            LISTEN_PORT="$DEFAULT_PORT"
            break
        elif [[ "$input_port" =~ ^[0-9]+$ ]] && (( input_port >= 1 && input_port <= 65535 )); then
            LISTEN_PORT="$input_port"
            break
        else
            ui_msgbox "错误" "端口号无效，请输入 1-65535 之间的数字。"
        fi
    done

    # 选择功能选项
    select_features

    install_dependencies

    local arch=$(detect_arch)
    log_info "检测到架构: $arch"

    log_step "创建安装目录: $INSTALL_DIR"
    mkdir -p "$INSTALL_DIR"

    local download_url
    download_url=$(get_download_url "$arch")
    if [ $? -ne 0 ]; then
        ui_msgbox "错误" "获取下载链接失败，请检查网络连接或稍后重试。"
        return 1
    fi

    log_step "下载 GoHTTPServer 二进制文件..."
    log_info "URL: $download_url"

    # --fail：HTTP 4xx/5xx（404 Release 未发布、代理付费墙、畸形响应等）一律按
    # 失败处理并返回非零退出码，防止错误页/垃圾内容被当作二进制直接落盘
    # （无 --fail 时 curl 遇 404 也返回 0，下面 is_elf_binary 只能拦住魔数不符的）。
    if ! curl -L --fail -o "$BINARY_PATH" "$download_url"; then
        rm -f "$BINARY_PATH"
        ui_msgbox "错误" "下载失败，请检查网络连接。"
        return 1
    fi

    # 验证下载的文件是否为有效的 ELF 二进制
    if ! is_elf_binary "$BINARY_PATH"; then
        log_error "下载的文件不是有效的 ELF 二进制文件"
        log_info "文件内容预览:"
        head -n 5 "$BINARY_PATH"
        rm -f "$BINARY_PATH"
        ui_msgbox "错误" "下载失败：获取到的不是有效的二进制文件。\n\n可能原因：\n1. 该版本的 Release 尚未发布\n2. 下载链接无效\n3. 网络连接问题\n\n请检查 GitHub/Gitee 仓库的 Releases 页面。"
        return 1
    fi

    chmod +x "$BINARY_PATH"
    log_success "GoHTTPServer 二进制文件安装完成: $BINARY_PATH"

    if ! check_systemd; then
        ui_msgbox "安装完成" "警告：未检测到 systemd，已跳过服务创建。\n\n您可以手动运行 GoHTTPServer：\n    $BINARY_PATH --port $LISTEN_PORT --root $ROOT_DIR"
        return
    fi

    create_systemd_service "$LISTEN_PORT"

    systemctl daemon-reload
    systemctl enable ${SERVICE_NAME}.service
    systemctl start ${SERVICE_NAME}.service

    if systemctl is-active --quiet ${SERVICE_NAME}.service; then
        log_success "GoHTTPServer 服务启动成功"
        show_access_info "$LISTEN_PORT"
    else
        ui_msgbox "错误" "GoHTTPServer 服务启动失败。\n\n查看日志: journalctl -u ${SERVICE_NAME} -f"
        return 1
    fi
}

# 检测二进制文件支持的参数
detect_supported_flags() {
    local supported_flags=()
    
    # 获取帮助信息
    local help_output=$("$BINARY_PATH" --help 2>&1 || true)
    
    # 检测各个参数
    if echo "$help_output" | grep -q "\-\-upload"; then
        supported_flags+=("upload")
    fi
    if echo "$help_output" | grep -q "\-\-delete"; then
        supported_flags+=("delete")
    fi
    if echo "$help_output" | grep -q "\-\-edit"; then
        supported_flags+=("edit")
    fi
    if echo "$help_output" | grep -q "\-\-login"; then
        supported_flags+=("login")
    fi
    
    echo "${supported_flags[@]}"
}

# Create systemd service file
create_systemd_service() {
    local port="$1"
    log_step "创建 systemd 服务..."

    # 检测二进制文件支持的参数
    log_step "检测二进制文件支持的参数..."
    local supported_flags=($(detect_supported_flags))
    log_info "支持的参数: ${supported_flags[*]}"

    # 构建启动参数（只添加支持的参数）
    local exec_args="--port ${port} --root ${ROOT_DIR}"
    
    if [ "$ENABLE_UPLOAD" = true ]; then
        if [[ " ${supported_flags[*]} " =~ " upload " ]]; then
            exec_args="$exec_args --upload"
        else
            log_warn "二进制文件不支持 --upload 参数，已跳过"
        fi
    fi
    
    if [ "$ENABLE_DELETE" = true ]; then
        if [[ " ${supported_flags[*]} " =~ " delete " ]]; then
            exec_args="$exec_args --delete"
        else
            log_warn "二进制文件不支持 --delete 参数，已跳过"
        fi
    fi
    
    if [ "$ENABLE_EDIT" = true ]; then
        if [[ " ${supported_flags[*]} " =~ " edit " ]]; then
            exec_args="$exec_args --edit"
        else
            log_warn "二进制文件不支持 --edit 参数，已跳过"
        fi
    fi
    
    if [ "$ENABLE_LOGIN" = true ]; then
        if [[ " ${supported_flags[*]} " =~ " login " ]]; then
            exec_args="$exec_args --login"
        else
            log_warn "二进制文件不支持 --login 参数，已跳过"
            log_warn "提示：请重新编译并发布包含 --login 功能的新版本"
        fi
    fi

    local service_file="/etc/systemd/system/${SERVICE_NAME}.service"
    cat > "$service_file" << EOF
[Unit]
Description=GoHTTPServer - HTTP File Server
Wants=network-online.target
After=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=${BINARY_PATH} ${exec_args} --db ${DB_FILE}
WorkingDirectory=${INSTALL_DIR}
Restart=always
RestartSec=5
User=root

[Install]
WantedBy=multi-user.target
EOF

    log_success "systemd 服务文件创建完成"

    # 显示配置信息
    log_info "服务配置:"
    log_info "  端口: $port"
    log_info "  数据文件夹: $ROOT_DIR"
    log_info "  上传: $ENABLE_UPLOAD"
    log_info "  删除: $ENABLE_DELETE"
    log_info "  编辑: $ENABLE_EDIT"
    log_info "  登录: $ENABLE_LOGIN"
}

# Show access information
show_access_info() {
    local port=${1:-$DEFAULT_PORT}
    local ip=$(hostname -I | awk '{print $1}')

    local content="安装完成！\n\n"
    content+="访问信息：\n"
    content+="  URL: http://${ip}:${port}\n"
    content+="  数据文件夹: ${ROOT_DIR}\n"

    if [ "$ENABLE_LOGIN" = true ]; then
        content+="\n登录信息：\n"
        content+="  默认账号: admin\n"
        content+="  默认密码: admin\n"
        content+="  (建议首次登录后修改密码)\n"
    fi

    content+="\n服务管理命令：\n"
    content+="  状态: systemctl status $SERVICE_NAME\n"
    content+="  启动: systemctl start $SERVICE_NAME\n"
    content+="  停止: systemctl stop $SERVICE_NAME\n"
    content+="  重启: systemctl restart $SERVICE_NAME\n"
    content+="  日志: journalctl -u $SERVICE_NAME -f"

    ui_msgbox "安装完成" "$content"
}

# Upgrade function
upgrade_gohttpserver() {
    log_step "升级 GoHTTPServer..."

    if ! is_installed; then
        ui_msgbox "错误" "GoHTTPServer 未安装。请先安装它。"
        return 1
    fi

    if ! check_systemd; then
        ui_msgbox "错误" "未检测到 systemd。无法管理服务。"
        return 1
    fi

    log_step "停止 GoHTTPServer 服务..."
    systemctl stop ${SERVICE_NAME}.service

    # 备份只保留一份：先清掉历史备份，再创建新备份，确保恢复时只有唯一目标。
    # （多次升级后历史 .backup.<ts> 会越积越多，且通配恢复会因多源而失败。）
    rm -f "${BINARY_PATH}.backup".*
    local backup_path="${BINARY_PATH}.backup.$(date +%Y%m%d_%H%M%S)"
    cp "$BINARY_PATH" "$backup_path"

    local arch=$(detect_arch)
    local download_url
    download_url=$(get_download_url "$arch")
    if [ $? -ne 0 ]; then
        log_error "获取下载链接失败，正在从备份恢复"
        mv "$backup_path" "$BINARY_PATH"
        systemctl start ${SERVICE_NAME}.service
        ui_msgbox "错误" "获取下载链接失败，已从备份恢复。"
        return 1
    fi

    # 下载到临时文件并校验后再替换：curl 不加 --fail 时 404 页面会被
    # 直接写进目标路径且退出码为 0，服务将因二进制损坏无法启动。
    log_step "下载最新版本..."
    local tmp_bin="$BINARY_PATH.download.tmp"
    if ! curl -L --fail --silent --show-error -o "$tmp_bin" "$download_url"; then
        rm -f "$tmp_bin"
        log_error "下载失败，正在从备份恢复"
        mv "$backup_path" "$BINARY_PATH"
        systemctl start ${SERVICE_NAME}.service
        ui_msgbox "错误" "下载失败，已从备份恢复。"
        return 1
    fi

    if ! is_elf_binary "$tmp_bin"; then
        rm -f "$tmp_bin"
        log_error "下载的文件不是有效的 ELF 二进制文件，正在从备份恢复"
        mv "$backup_path" "$BINARY_PATH"
        systemctl start ${SERVICE_NAME}.service
        ui_msgbox "错误" "下载失败：获取到的不是有效的二进制文件，已从备份恢复。"
        return 1
    fi

    mv "$tmp_bin" "$BINARY_PATH"
    chmod +x "$BINARY_PATH"

    log_step "重启 GoHTTPServer 服务..."
    systemctl start ${SERVICE_NAME}.service

    if systemctl is-active --quiet ${SERVICE_NAME}.service; then
        # 升级成功且服务正常：清理本次升级的备份，避免长期累积。
        # （失败分支不清理，保留现场供回滚排查。）
        rm -f "$backup_path"
        ui_msgbox "升级完成" "GoHTTPServer 升级成功。"
    else
        ui_msgbox "错误" "服务在升级后未能启动，请检查日志。"
    fi
}

# Uninstall function
uninstall_gohttpserver() {
    log_step "卸载 GoHTTPServer..."

    if ! is_installed; then
        ui_msgbox "提示" "GoHTTPServer 未安装。"
        return 0
    fi

    if ! ui_yesno "确认卸载" "这将删除 GoHTTPServer 二进制文件和服务。\n\n您确定要继续吗？"; then
        log_info "卸载已取消"
        return 0
    fi

    # 询问是否删除用户数据
    local delete_data=false
    if ui_yesno "删除用户数据" "是否同时删除用户数据？\n\n数据目录：$DATA_DIR\n\n包括共享文件、配置文件等。\n此操作不可恢复！"; then
        delete_data=true
    fi

    # 询问是否删除登录数据库（使用 --login 时生成）
    local delete_db=false
    if [ -f "$DB_FILE" ]; then
        if ui_yesno "删除登录数据库" "检测到登录数据库：$DB_FILE\n\n该数据库保存了登录账号信息（使用 --login 功能时生成）。\n是否一并删除？\n此操作不可恢复！"; then
            delete_db=true
        fi
    fi

    if check_systemd; then
        log_step "停止并禁用服务..."
        systemctl stop ${SERVICE_NAME}.service >/dev/null 2>&1
        systemctl disable ${SERVICE_NAME}.service >/dev/null 2>&1
        rm -f "/etc/systemd/system/${SERVICE_NAME}.service"
        systemctl daemon-reload
        log_success "systemd 服务已删除"
    fi

    log_step "删除二进制文件..."
    rm -f "$BINARY_PATH"
    log_success "GoHTTPServer 二进制文件已删除"

    # 删除登录数据库（含 SQLite 的 -shm / -wal 附属文件）
    if [ "$delete_db" = true ]; then
        log_step "删除登录数据库..."
        rm -f "$DB_FILE" "${DB_FILE}-shm" "${DB_FILE}-wal"
        log_success "登录数据库已删除"
    fi

    # 删除用户数据目录
    if [ "$delete_data" = true ]; then
        log_step "删除用户数据..."
        if [ -d "$DATA_DIR" ]; then
            rm -rf "$DATA_DIR"
            log_success "用户数据已删除：$DATA_DIR"
        else
            log_info "数据目录不存在：$DATA_DIR"
        fi
    fi

    # 不保留任何数据时（用户数据已删且无数据库残留），删除整个安装目录
    if [ "$delete_data" = true ] && [ ! -f "$DB_FILE" ]; then
        log_step "删除安装目录..."
        rm -rf "$INSTALL_DIR"
        log_success "安装目录已删除：$INSTALL_DIR"
    else
        # 尝试在目录为空时删除该目录
        rmdir "$INSTALL_DIR" 2>/dev/null || log_info "安装目录 $INSTALL_DIR 不为空，未删除"
    fi

    # 卸载结果提示（依据安装目录是否仍存在）
    if [ ! -d "$INSTALL_DIR" ]; then
        ui_msgbox "卸载完成" "GoHTTPServer 卸载完成。\n\n二进制文件、用户数据及安装目录均已删除。"
    elif [ "$delete_data" = true ]; then
        ui_msgbox "卸载完成" "GoHTTPServer 卸载完成。\n\n用户数据已删除。\n安装目录保留：$INSTALL_DIR"
    else
        ui_msgbox "卸载完成" "GoHTTPServer 卸载完成。\n\n数据文件保留在 $DATA_DIR"
    fi
}

# Show service status
show_status() {
    if ! is_installed; then
        ui_msgbox "错误" "GoHTTPServer 未安装。"
        return
    fi
    if ! check_systemd; then
        ui_msgbox "错误" "未检测到 systemd。无法获取服务状态。"
        return
    fi
    if tui_enabled; then
        local status_output
        status_output=$(systemctl status ${SERVICE_NAME}.service --no-pager -l 2>&1)
        ui_msgbox "服务状态" "$status_output"
    else
        log_step "GoHTTPServer 服务状态:"
        systemctl status ${SERVICE_NAME}.service --no-pager -l
        read -r -p "按回车键继续..." _
    fi
}

# Show service logs
show_logs() {
    if ! is_installed; then
        ui_msgbox "错误" "GoHTTPServer 未安装。"
        return
    fi
    if ! check_systemd; then
        ui_msgbox "错误" "未检测到 systemd。无法获取服务日志。"
        return
    fi
    # 日志为实时流，直接在终端显示
    if tui_enabled; then
        clear
    fi
    log_step "查看 GoHTTPServer 服务日志 (按 Ctrl+C 退出)..."
    journalctl -u ${SERVICE_NAME} -f --no-pager
}

# Restart service
restart_service() {
    if ! is_installed; then
        ui_msgbox "错误" "GoHTTPServer 未安装。"
        return
    fi
    if ! check_systemd; then
        ui_msgbox "错误" "未检测到 systemd。无法重启服务。"
        return
    fi
    log_step "重启 GoHTTPServer 服务..."
    systemctl restart ${SERVICE_NAME}.service
    if systemctl is-active --quiet ${SERVICE_NAME}.service; then
        ui_msgbox "成功" "服务重启成功。"
    else
        ui_msgbox "错误" "服务重启失败，请检查日志。"
    fi
}

# Stop service
stop_service() {
    if ! is_installed; then
        ui_msgbox "错误" "GoHTTPServer 未安装。"
        return
    fi
    if ! check_systemd; then
        ui_msgbox "错误" "未检测到 systemd。无法停止服务。"
        return
    fi
    log_step "停止 GoHTTPServer 服务..."
    systemctl stop ${SERVICE_NAME}.service
    ui_msgbox "成功" "服务已停止。"
}


# Main menu
main_menu() {
    while true; do
        show_banner

        local choice
        choice=$(ui_menu "GoHTTPServer 安装器" "请选择操作：" \
            "1" "安装 GoHTTPServer" \
            "2" "升级 GoHTTPServer" \
            "3" "卸载 GoHTTPServer" \
            "4" "查看状态" \
            "5" "查看日志" \
            "6" "重启服务" \
            "7" "停止服务" \
            "8" "退出")

        # 用户在 TUI 中取消（ESC/Cancel）则退出
        if [ $? -ne 0 ] && tui_enabled; then
            clear
            exit 0
        fi

        case $choice in
            1) install_binary ;;
            2) upgrade_gohttpserver ;;
            3) uninstall_gohttpserver ;;
            4) show_status ;;
            5) show_logs ;;
            6) restart_service ;;
            7) stop_service ;;
            8) 
                tui_enabled && clear
                exit 0 
                ;;
            *) ui_msgbox "错误" "无效选项" ;;
        esac

        # 纯文本模式下单次执行后退出循环（保持原有行为，避免输出被覆盖）
        if ! tui_enabled; then
            break
        fi
    done
}

# Main execution
check_root
detect_mirror
detect_tui
main_menu
