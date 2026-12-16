<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import UiButton from '@/components/ui/UiButton.vue'
import UiField from '@/components/ui/UiField.vue'
import UiSwitch from '@/components/ui/UiSwitch.vue'
import { clientBrandingApi, type ClientBrandingConfig, type ClientBrandingScope } from '@/api'
import { errorMessage, toast } from '@/stores/toast'

const MAX_ICON_BYTES = 512 * 1024

const loaded = ref(false)
const saving = ref(false)
const uploading = ref(false)
const deletingIcon = ref(false)
const fileInput = ref<HTMLInputElement | null>(null)

const form = reactive({
  server_name: '',
  scope: 'share' as ClientBrandingScope,
  override_user_avatar: false,
  has_icon: false,
  icon_hash: '',
  icon_content_type: '',
})

const iconPreviewSrc = computed(() => (form.has_icon ? clientBrandingApi.iconUrl(form.icon_hash || String(Date.now())) : ''))

function applyConfig(cfg: ClientBrandingConfig) {
  form.server_name = cfg.server_name || ''
  form.scope = cfg.scope === 'all' ? 'all' : 'share'
  form.override_user_avatar = Boolean(cfg.override_user_avatar)
  form.has_icon = Boolean(cfg.has_icon)
  form.icon_hash = cfg.icon_hash || ''
  form.icon_content_type = cfg.icon_content_type || ''
}

async function load() {
  try {
    const cfg = await clientBrandingApi.get()
    applyConfig(cfg)
    loaded.value = true
  } catch (error) {
    toast.error(errorMessage(error, '读取客户端名称与图标设置失败'))
  }
}

onMounted(load)

async function save() {
  saving.value = true
  try {
    const saved = await clientBrandingApi.update({
      server_name: form.server_name.trim(),
      scope: form.scope,
      override_user_avatar: form.override_user_avatar,
    })
    applyConfig(saved)
    toast.success('客户端名称与图标设置已保存')
  } catch (error) {
    toast.error(errorMessage(error, '保存失败'))
  } finally {
    saving.value = false
  }
}

function triggerUpload() {
  fileInput.value?.click()
}

async function onFileSelected(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = ''
  if (!file) return
  if (file.size > MAX_ICON_BYTES) {
    toast.error('图片大小不能超过 512 KB')
    return
  }
  uploading.value = true
  try {
    const saved = await clientBrandingApi.uploadIcon(file)
    applyConfig(saved)
    toast.success('客户端图标已上传')
  } catch (error) {
    toast.error(errorMessage(error, '上传图标失败'))
  } finally {
    uploading.value = false
  }
}

async function removeIcon() {
  deletingIcon.value = true
  try {
    const saved = await clientBrandingApi.deleteIcon()
    applyConfig(saved)
    toast.success('已清除自定义图标')
  } catch (error) {
    toast.error(errorMessage(error, '清除图标失败'))
  } finally {
    deletingIcon.value = false
  }
}
</script>

<template>
  <div v-if="loaded">
    <section class="group">
      <h2>客户端名称与图标</h2>
      <p class="faint p">
        统一改写 Emby 客户端登录及首页读取到的默认服务器名称与图标。无论当前分配到普通反代服还是 115 302 直连服，都能对外呈现一致的品牌形象。
      </p>

      <UiField
        label="默认服务器名称"
        for="cb-server-name"
        help="最多 64 个字符；留空则保持上游 Emby 源站原名。"
      >
        <input
          id="cb-server-name"
          v-model="form.server_name"
          class="input"
          type="text"
          maxlength="64"
          placeholder="例如：云渡影院（留空保留源站原名）"
        />
      </UiField>

      <UiField
        label="生效范围"
        for="cb-scope"
        help="「仅分享账号」只作用于分享账号及其专属入口，保留你直连代理站点时的源站原名；「全部站点入口」对所有代理入口一视同仁。"
      >
        <select id="cb-scope" v-model="form.scope" class="select">
          <option value="share">仅分享账号（推荐）</option>
          <option value="all">全部站点入口</option>
        </select>
      </UiField>

      <UiField
        label="统一服务器图标"
        help="支持 PNG / JPG / GIF / WebP / ICO，最大 512 KB，建议使用 256×256 正方形透明 PNG。图标会自动接管 favicon、touchicon 与 Web/App 品牌 Logo。"
      >
        <div class="icon-row">
          <div class="icon-box" :class="{ empty: !form.has_icon }">
            <img v-if="form.has_icon" :src="iconPreviewSrc" alt="客户端统一图标预览" />
            <span v-else class="faint icon-placeholder">未设置</span>
          </div>
          <div class="icon-controls">
            <input
              ref="fileInput"
              type="file"
              class="hidden-file"
              accept="image/png,image/jpeg,image/gif,image/webp,image/x-icon,.ico"
              @change="onFileSelected"
            />
            <div class="btn-row">
              <UiButton size="sm" :loading="uploading" @click="triggerUpload">
                {{ form.has_icon ? '更换图标' : '上传图标' }}
              </UiButton>
              <UiButton
                v-if="form.has_icon"
                size="sm"
                variant="ghost"
                :loading="deletingIcon"
                @click="removeIcon"
              >
                清除图标
              </UiButton>
            </div>
            <small class="faint">
              {{ form.has_icon ? `已生效 · ${form.icon_content_type || 'image'} · #${form.icon_hash}` : '未上传时保持各源站原图标' }}
            </small>
          </div>
        </div>
      </UiField>

      <UiSwitch
        v-model="form.override_user_avatar"
        label="同步接管用户头像"
        description="开启后，Emby 客户端中的用户头像（/Users/*/Images/Primary）也会统一显示上方图标，并在登录与用户信息中自动刷新缓存标签（未上传图标时不会生效）。"
      />

      <div class="tip-box">
        <strong>兼容性说明</strong>
        <ul>
          <li>普通反代服与 <strong>115 / 网盘 302 直连服</strong> 均完整支持；改写仅发生在登录与元信息接口，完全不影响 302 视频流直连速度。</li>
          <li>Emby Web、官方 App、SenPlayer、Yamby 等会同时生效自定义名称与图标；Infuse / VidHub 等第三方播放器使用内置图标，会自动显示这里配置的默认服务器名称。</li>
          <li>修改后如旧客户端仍显示原名或旧图，下拉刷新或重新登录一次即可更新本地缓存。</li>
        </ul>
      </div>

      <div class="actions">
        <UiButton variant="primary" :loading="saving" @click="save">保存</UiButton>
      </div>
    </section>
  </div>
  <p v-else class="faint">正在读取…</p>
</template>

<style scoped>
.group { display: flex; flex-direction: column; gap: 18px; }
h2 { margin: 0; font-size: 16px; font-weight: 700; letter-spacing: -0.015em; }
.p { margin: -8px 0 0; font-size: 13.5px; line-height: 1.6; }
.icon-row { display: flex; align-items: center; gap: 16px; }
.icon-box {
  width: 68px;
  height: 68px;
  flex: 0 0 auto;
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 14px;
  border: 1px solid var(--border);
  background: var(--surface-2);
  overflow: hidden;
}
.icon-box img { width: 100%; height: 100%; object-fit: contain; display: block; }
.icon-placeholder { font-size: 12px; }
.icon-controls { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.btn-row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.hidden-file { display: none; }
.tip-box {
  padding: 12px 14px;
  border-radius: var(--radius-sm);
  background: var(--surface-2);
  border: 1px solid var(--border);
  font-size: 12.5px;
  line-height: 1.6;
  color: var(--text-2);
}
.tip-box strong { color: var(--text); font-weight: 600; }
.tip-box ul { margin: 6px 0 0; padding-left: 18px; }
.tip-box li { margin: 2px 0; }
.actions { display: flex; justify-content: flex-end; }
</style>
