# User stories of the UI

Each line: what the operator does, and what must happen. `task ui-test` runs them in a browser against a fake AWS
(`test/ui/stories.test.js`, and `test/ui/ui.test.js` for the pages). After each step it reads the files in the fake S3
and the calls to the fake EC2. A real boot, disk 1, SSM and the run of a script are not in the fake.

1. A new machine starts. The operator opens the list and sees it in stage 0.
2. The operator uploads a stage 2 script, creates a definition with a pair of commit-tag images (Rocky 10) and that script, and gives it to the machine. The script and the definition are in S3, and the machine shows the values.
3. The operator installs the machine. The question names it and says that disk 1 is wiped. Cancel changes nothing in S3. After yes, `install` is set, the machine is rebooted, and the page follows it to stage 2.
4. The operator holds a machine with a reboot. It stays in stage 0 and the report says why. After clear hold it boots stage 2 again.
5. The operator selects two machines and installs Ubuntu 26.04 through a changed definition. Both names are in the question, both get `install` and a reboot, and both come up with the Ubuntu images.
6. The operator boots local with an install pending. Stage 2 boots, nothing is installed, and `install` stays. Clear local, then clear install, leave no file.
7. The operator reboots one machine from the UI. It asks first, and only that machine is rebooted.
8. A machine with own values uses them in place of the definition.
9. A definition names an image that does not exist. Check names the file and the image, and the operator repairs it in the UI. Check is clean after that.
10. A terminated machine, and one that EC2 does not know, show as gone. Forget deletes the folder. Delete of a definition or a script that is in use is refused with the reason. Unused ones are deleted.
