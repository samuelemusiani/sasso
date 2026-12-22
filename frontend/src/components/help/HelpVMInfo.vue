<script setup lang="ts">
import HelpParagraph from '@/components/help/HelpParagraph.vue'
import HelpPage from '@/components/help/HelpPage.vue'
</script>

<template>
  <HelpPage>
    <HelpParagraph>
      <template #title>Introduction</template>
      <p>In this page you find the general information about the virtual machine.</p>
      <p>You can also start, stop, restart or delete the virtual machine.</p>
      <p>
        With the "Edit" button you can change the name of a stopped virtual machine and its
        <b class="text-info">Include Global SSH Keys</b> and
        <b class="text-info">Upgrade Packages</b> options. The name is also the hostname of the VM.
        The changes apply at the next start, when your SSH client will probably warn you that the
        host key of the VM has changed.
      </p>
      <p>
        Disabling the global SSH keys does not remove those already in the VM: delete them from
        <b>~/.ssh/authorized_keys</b> inside the VM.
      </p>
      <p>
        All VMs have a lifetime and you can extend it here. Be aware that you can only extend the
        lifetime of the VM if you have enough resources in your account.
      </p>
    </HelpParagraph>
  </HelpPage>
</template>
