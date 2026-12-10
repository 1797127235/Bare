// Package dirfs 把 vfs 树物化成一个普通目录。它是在没有 /dev/fuse 的
// 环境下使用的调试/降级后端（设计 §7）。
package dirfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/1797127235/bare/packages/mount/vfs"
)

// Remove 删除已物化的树。它会先恢复只读目录的写权限，确保删除能够成功；
// 用于卸载/清理。
func Remove(target string) error {
	_ = filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 尽力而为
		}
		if d.IsDir() {
			_ = os.Chmod(path, 0755)
		}
		return nil
	})
	return os.RemoveAll(target)
}

// Materialize 把树写到 target 下；target 必须不存在或为空。
// 文件先以可写方式创建，再自底向上 chmod 成最终模式（可能是只读），
// 这样只读目录不会阻塞子节点的创建。
func Materialize(root *vfs.Node, target string) error {
	entries, err := os.ReadDir(target)
	if err == nil && len(entries) > 0 {
		return fmt.Errorf("target %s is not empty", target)
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := create(root, target); err != nil {
		return err
	}
	return chmod(root, target)
}

// RefreshFile 供降级目录后端在工具执行清缓存后，原地刷新已落盘的只读资料文件。
// 先临时放开所在目录写权限，通过临时文件改名原子替换，再恢复原本只读权限。
func RefreshFile(target, relPath string, data []byte) error {
	full := filepath.Join(target, relPath)
	parent := filepath.Dir(full)
	if err := os.Chmod(parent, 0755); err != nil {
		return err
	}
	defer os.Chmod(parent, 0555)
	tmp := full + ".tmp"
	if err := os.WriteFile(tmp, data, 0444); err != nil {
		return err
	}
	if err := os.Rename(tmp, full); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func create(n *vfs.Node, path string) error {
	if n.IsDir() {
		if err := os.MkdirAll(path, 0755); err != nil {
			return err
		}
		for _, c := range n.Children {
			if err := create(c, filepath.Join(path, c.Name)); err != nil {
				return err
			}
		}
		return nil
	}
	return os.WriteFile(path, n.Data, 0644)
}

func chmod(n *vfs.Node, path string) error {
	if n.IsDir() {
		for _, c := range n.Children {
			if err := chmod(c, filepath.Join(path, c.Name)); err != nil {
				return err
			}
		}
	}
	return os.Chmod(path, n.Mode.Perm())
}
